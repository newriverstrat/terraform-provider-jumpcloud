# Releasing

This is a fork of [cheelim1/terraform-provider-jumpcloud](https://github.com/cheelim1/terraform-provider-jumpcloud),
published to the Terraform Registry as **`newriverstrat/jumpcloud`**.

## Branch model

| Branch | Purpose |
|---|---|
| `master` | Mirrors upstream, untouched. Keeps our diff against upstream clean so we can keep pulling their changes and sending them PRs. |
| `nrs-master` | Our line. Everything we build and release comes from here. |

Fork-only changes (release plumbing, docs pointing at the fork) land on `nrs-master` via PR.
Provider work follows the workflow below: it goes upstream first and reaches `nrs-master` by
syncing.

To pick up upstream changes:

```bash
git fetch upstream                 # git@github.com:cheelim1/terraform-provider-jumpcloud.git
git checkout master && git merge --ff-only upstream/master && git push origin master
git checkout nrs-master && git merge master      # resolve, PR if non-trivial
```

### Workflow: work in progress is based on `nrs-master`, upstream PRs on `master`

Two kinds of branch, with different bases:

- **Work in progress** (what we build, review and test) is based on `nrs-master`. Such a branch
  carries the fork's release plumbing (`.goreleaser.yml`, the workflows), so a prerelease built from
  it is released correctly (see "Prerelease / test builds" below) and it can be installed and tested
  in a real workspace before upstream has accepted it.
- **Upstream PRs** are built against `upstream/master`, on a separate branch based on `master`.
  We never build release candidates from these: they lack the release plumbing, and what gets
  tested and released is the `nrs-master`-based branch they were made from.

1. **Build and test.** Branch from `nrs-master` and open a PR against `nrs-master` for review (a
   draft while untested). Cut prereleases from the branch to test it. Keep the work out of the
   fork-only files, so the next step stays clean.
2. **Send it upstream.** The upstream PR comes from a separate branch based on `master` that holds
   only the work's commits. Never base an upstream PR on `nrs-master`: its diff would carry the
   fork-only files. Don't cut release candidates from the upstream branch.

   ```bash
   git switch -c my-work-upstream my-work                # a copy of the work branch
   git rebase --onto master nrs-master my-work-upstream  # replay only its commits onto master
   git push origin my-work-upstream                      # open the upstream PR from this branch
   ```

   The fork PR from step 1 stays open for review and test builds. It is closed, not merged, when
   the work lands upstream, because the synced upstream commits replace it (merging both would
   duplicate the change). If we can't wait for upstream, merging it into `nrs-master` is the
   transient exception described below.
3. **When it lands upstream.** Fast-forward `master`, then merge `master` into `nrs-master` by PR
   (the catch-up above), close the fork PR and delete its branches, and cut the release from
   `nrs-master`.

Merge `nrs-master` into long-lived work branches from time to time, so they keep picking up changes
to the release plumbing.

### Policy: stay as close to upstream as possible

The goal is a fork that is **closely in sync with upstream**. `nrs-master` should equal
`upstream/master` plus a small, deliberate set of fork-only changes:

- CI / release plumbing: `.github/workflows/ci.yml`, `.github/workflows/release.yml`, `.goreleaser.yml`, `RELEASING.md`
- Pointing user-facing docs and examples at `newriverstrat/jumpcloud`: `README.md`, `docs/index.md`, `examples/*/versions.tf`

Provider code changes are **not** fork-only: the intent is that they go upstream and reach `nrs-master`
by syncing, and by default in-flight work stays on its own branch (see the workflow above). As an
exception, `nrs-master` may temporarily carry in-flight provider work as an integration branch, for
example when features are built concurrently and we can't wait for the upstream maintainer. Treat that
as transient: each in-flight change should have an upstream PR, and drops out of the fork-only set
once upstream merges it.

### Full upstream resync

Once our PRs are accepted upstream, rebuild `nrs-master` instead of merging, so the tree stays clean:

```bash
git fetch upstream origin
git diff --stat upstream/master origin/nrs-master   # must list only the fork-only files above;
                                                    # anything else is in-flight provider work still
                                                    # awaiting upstream: stop, don't drop it, and ask
git checkout -B nrs-master upstream/master
git checkout origin/nrs-master -- <the fork-only files>
git commit -m "Fork-only changes: CI/release, newriverstrat registry docs"
git push --force-with-lease origin nrs-master       # rewrites nrs-master; get explicit sign-off first
```

Merging `upstream/master` into `nrs-master` remains fine for routine catch-up between full resyncs.

## One-time setup

Only needed once per repo. All of it is outside the code.

### 1. Signing key

The Terraform Registry will not accept a release whose `SHA256SUMS` isn't GPG-signed.

```bash
gpg --full-generate-key          # RSA 4096; use a passphrase
gpg --list-secret-keys --keyid-format=long      # note the key ID
gpg --armor --export-secret-keys <KEY_ID>       # -> GPG_PRIVATE_KEY secret
gpg --armor --export <KEY_ID>                   # -> upload to the registry (step 3)
```

### 2. Repository secrets

Settings → Secrets and variables → Actions:

| Secret | Value |
|---|---|
| `GPG_PRIVATE_KEY` | ASCII-armored **private** key from step 1 |
| `PASSPHRASE` | That key's passphrase |

(`GITHUB_TOKEN` is provided automatically — nothing to add.)

### 3. Registry

1. Sign in to [registry.terraform.io](https://registry.terraform.io) with the GitHub org account.
2. User settings → **Signing Keys** → add the ASCII-armored **public** key from step 1.
3. **Publish** → **Provider** → select `terraform-provider-jumpcloud`.

The repo must stay public and keep the `terraform-provider-` name prefix — the registry
requires both.

## Versioning

Our releases use a **`v100.x.x`** series, starting at `v100.0.0`. Upstream is on `v0.3.x` and
realistically will never reach `v100`, so a version number alone tells you unambiguously whose
release it is — no need to check the namespace.

This is enforced, not just convention: the release workflow refuses any tag outside `v100.x.x`.
That also closes a footgun worth knowing about — upstream's tags are reachable from our history,
so `git fetch upstream --tags && git push origin --tags` would otherwise publish *their* code
under our namespace. Now such a tag fails the version check before anything is built.

## Cutting a release

```bash
git checkout nrs-master && git pull
git tag v100.0.0
git push origin v100.0.0
```

The `release` workflow then builds every platform, signs the checksums, and creates the GitHub
release. The registry ingests it within a few minutes.

Verify at `https://registry.terraform.io/providers/newriverstrat/jumpcloud/latest`.

## Prerelease / test builds from an arbitrary revision

To publish a build of a branch, tag or SHA — e.g. to install a fix in a real workspace before
committing to a release — run the `release` workflow manually:

**Actions → release → Run workflow**, with:

| Input | Example | |
|---|---|---|
| `revision` | `chore/some-fix`, or a SHA | The revision to build. Defaults to `nrs-master`. A branch must be based on `nrs-master` (see below). |
| `version` | `v100.1.0-rc.1` | The version to publish. Must be in the `v100.x.x` series and must not already exist. |

The workflow creates the tag at that revision for you and publishes from it. A version with a
prerelease suffix is marked as a prerelease on GitHub (`prerelease: auto` in `.goreleaser.yml`),
provided the revision being built contains that setting; see the first caveat below.

Consume a prerelease by pinning it exactly — Terraform will not select a prerelease from a range
constraint:

```hcl
jumpcloud = {
  source  = "newriverstrat/jumpcloud"
  version = "100.1.0-rc.1"
}
```

Three things to know:

- **Build prereleases from branches based on `nrs-master`.** Only the workflow file comes from
  `nrs-master`; GoReleaser reads its config from the revision that is checked out. `prerelease: auto`
  is one of the fork-only lines (see the policy above), so a branch based on `master` or
  `upstream/master` doesn't have it. Building such a branch publishes the version as a **full
  release** on GitHub, and it takes the "Latest" label from the real latest release. The built files
  and signatures are unaffected, only those GitHub flags. This is why release candidates are built
  only from work branches based on `nrs-master`, never from the `master`-based upstream branches
  (see the workflow above). If it happens anyway, fix the flags:

  ```bash
  gh release edit v100.3.0-rc.1 --prerelease --latest=false
  gh release edit <the previous latest version> --latest
  ```

  Check with `gh release list` that the prerelease shows as `Pre-release` and the real latest
  release as `Latest`.
- **Versions are immutable once the registry has ingested them.** You cannot re-publish
  `v100.1.0-rc.1` with different code — bump to `-rc.2`. The workflow refuses to reuse an existing
  tag for this reason.
- **The tag is real and stays behind.** Prerelease tags accumulate in the repo; delete them (tag
  and GitHub release) once the final version ships, if you want the history tidy.

### Re-running a failed release

If a run fails *after* the tag was pushed, re-run it from the Actions tab against that existing
tag — don't delete and re-push the tag. Note the manual form above refuses an existing version,
so use the Actions "Re-run jobs" button on the original run rather than dispatching a new one.

## Consuming it

```hcl
terraform {
  required_providers {
    jumpcloud = {
      source  = "newriverstrat/jumpcloud"
      version = "100.0.0"
    }
  }
}
```

Note that `newriverstrat/jumpcloud` and `cheelim1/jumpcloud` are *different providers* to
Terraform, not two versions of one. Moving an existing state between them is:

```bash
terraform state replace-provider cheelim1/jumpcloud newriverstrat/jumpcloud
```

which is also how we'd move **back** to upstream if our changes land there and the fork stops
earning its keep.
