# Releasing blooder

Mirrors the previous blooder flow (pubspec version = tag),
adapted to the Blood-only backend repo: the Dart package
lives in the separate godash repo with its own versioning;
this repo's release unit is the Blood package.

## Version source of truth

- `version` in `package.blood` (SemVer string) is the release
  version.
- The git tag `v<version>` must match it exactly. One tag
  covers the whole repo (Blood package + templates + CLI).
- App projects pin this repo by git tag:
  `blooder new <version>` rewrites the scaffolded dependency
  to `.Git { url: "https://github.com/nosuta/blooder", tag:
  "v<version>" }` (see `cmd/blooder`). Without a version,
  `new` keeps the local path dependency for development.

## Cutting a release

1. Bump `version` in `package.blood`. SemVer against the
   backend-author surface: generated handlers/dispatchers
   and the `blooder.rpc` service contracts are the public
   Blood API — breaking changes there are major bumps (the
   Go→Blood handler replacement was the v1-class break;
   pre-1.0, treat every minor as potentially breaking and
   still bump major for handler-shape changes).
2. `scripts/parity.sh --full` green.
3. Commit the bump on `main`.
4. Annotated tag: `git tag -a vX.Y.Z -m "blooder vX.Y.Z"`.
5. Push branch and tag: `git push origin main vX.Y.Z`.

## Never move a published tag

Once a tag is pushed it is immutable. Consumers pin by tag
in their `package.lock`; deleting and recreating a pushed
tag silently changes what their lockfiles resolve to.
Fixes ship as a new patch tag (`vX.Y.Z+1`); if a tag was
cut on the wrong commit before pushing, delete it locally
and re-cut — that is the only safe window.

## Between releases

Consumers developing against unreleased code use a path
dependency (`../blooder`) or a branch pin; nothing between
tags is a supported consume point.
