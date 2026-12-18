# Releasing Porch

Porch-specific release steps. Versioning and the general release policy are in the
[kptdev governance repo](https://github.com/kptdev/governance).

## Release Notes

Every PR fills in a `## Release Notes` section (see `.github/PULL_REQUEST_TEMPLATE.md`),
enforced by the `Release Notes Summary` check. The release notes are built from those sections.

1. Generate a draft against the exact commit you will tag:

   ```bash
   ./scripts/util/generate-release-notes.sh <previous-tag> <commit-sha> <new-tag> > notes.md
   ```

   - For a release, `<previous-tag>` is the previous release (e.g. `v1.6.4` for `v1.6.5`),
     so the notes cover all pre-releases in between.
   - For a pre-release, use the previous pre-release (e.g. `v1.6.5-pre.1` for `v1.6.5-pre.2`).
   - Use a commit SHA, not `main`, so PRs merged while you prepare the release are not included.

2. Edit `notes.md`:
   - Write the 2-3 line summary at the top.
   - Fill in **Upgrade notes** (migrations, moved or removed flags and config), or delete it.
   - Move each **Unclassified** PR into a section, then delete the section.

3. Create the GitHub release with a new tag on the same commit, and paste `notes.md` as the
   description. Do not use **Generate release notes**. From the CLI:

   ```bash
   gh release create <new-tag> --target <commit-sha> --notes-file notes.md
   ```

Publishing a root release (`vX.Y.Z`) pushes the tag, which runs `.github/workflows/release.yaml`
and `.github/workflows/image-build-push-release.yaml`. GoReleaser (`release/tag/goreleaser.yaml`)
keeps the existing release description because no `release.mode` is set (default `keep-existing`).

## API Module Releases

The `api/` module is released separately with `api/` tags (e.g. `api/v1.6.4`). Pass `api/`
tags and the script lists only the PRs that changed `api/`:

```bash
./scripts/util/generate-release-notes.sh api/v1.6.4 <commit-sha> api/v1.6.5 > api-notes.md
```

Root release notes (`v1.6.5`) list every PR, including those that changed `api/`.

No workflow runs on `api/` tags, so the GitHub release created in step 3 is the whole `api/` release.
