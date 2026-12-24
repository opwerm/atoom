# 0063. The repository continues at `opwerm/atoom`

Status: accepted, 2026-12-24 (owner decision). Partly supersedes [0061](0061-modules-are-named-under-atoom-id.md): where the repository is. The names of the modules and of the crates stay as 0061 set them.

## Context

The repository was `truvity/atoom`. It continues as the public repository `opwerm/atoom`. Since [0061](0061-modules-are-named-under-atoom-id.md) an importer writes `atoom.id`, not the address of the repository, so a move changes what the site serves and no importer.

## Decision

- **`opwerm/atoom` starts with the same commits and tags**: `master` and every tag, each tag object unchanged. No other branch is copied. `truvity/atoom` stays as it is.
- **No version is tagged in `truvity/atoom` after the move.** Two repositories that tag the same version with different trees would give one module version two contents, and the Go checksum database keeps the first one for ever.
- **`atoom.id` points at `opwerm/atoom`** (the `go-import` tag and the redirect of `/git`). It is switched before the first release from `opwerm/atoom`, because that release reads its own modules through `atoom.id`.
- **Releases, images and attestations made before the move stay where they are**: on `truvity/atoom` and under `ghcr.io/truvity/`. They are not copied or made again. New ones are under `opwerm`.
- **Issues and pull requests are not moved.** A number in a record or in the changelog is a number of `truvity/atoom`.
- **The licence is MIT and the copyright line stays.**
- **A person makes the release tags** with `just release-tag`, because `opwerm` has no App for the release bot ([0045](0045-release-tags-are-cut-by-the-release-bot.md) stands for when it has one).
- **The shared workflows and actions of `truvity/ci-workflows` and `truvity/ci-actions` stay in use.** Both are public, under MIT, and pinned by commit.

## Consequences

- A consumer of `atoom.id` changes nothing: the commits, the tags and the module contents are the same.
- A consumer that names the repository by its address (an old release under `github.com/truvity/atoom`, an image under `ghcr.io/truvity/`) keeps working and gets no new version there.
- A check of an old release says `--repo truvity/atoom`; of a new one, `--repo opwerm/atoom`.

## Roads not taken

| Road | Why not |
| --- | --- |
| Transfer the repository | `truvity/atoom` stays as it is |
| Start with a new history | The same tags must give the same module contents |
| Push the old images and releases again under `opwerm` | Their attestations name the workflow of `truvity/atoom`; a copy would not verify as they do |
