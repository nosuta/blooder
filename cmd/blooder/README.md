# blooder CLI (Blood port)

The blooder project driver — `new`/`prepare`/`proto`/`lib`/`web`/
`android`/`ios`/`macos`/`clean`/`reset`/`upgrade`/`doctor` —
implemented in Blood over `std.sys.Process`/`std.sys.Fs`
(Phase 6). It replaces blooder's Go CLI + generated shell scripts
for the Blood backend workflow; the Dart-side commands blooder
owns (flutter create details, licenses) stay blooder's, per the
Phase 4 hybrid decision.

## Build

```sh
blood build blooder.main -o blooder   # from this directory
./blooder --version
./blooder doctor
```

## Template embedding

Blood 0.0.25 has no go:embed equivalent, so the scaffold template
(`_template/_blood`) and `web/worker.js` are embedded as generated
Blood string constants in `template_data.blood`:

```sh
scripts/gen_template_data.sh   # after editing _template/_blood or web/worker.js
```

## Design notes / deviations from blooder's CLI

- Subprocesses are argv calls (`std.sys.Process`), not generated
  `/bin/sh` scripts; `/bin/sh` is used only for `find` listings,
  `rm -rf`, and the web wasm build env.
- Codegen plugins (`protoc-gen-blooder`, `gen-blood-wiring`)
  are still Go binaries, built on demand into `<project>/.blooder/bin`
  (interim hybrid distribution). `--go <path>` / `$BLOODER_GO` /
  `custom.mk BLOODER_GO` select the Go binary, as in blooder.
- `new <version>` pins the blooder Blood dependency to a git tag
  (`.Git { url: "https://github.com/nosuta/blooder", tag: ... }`);
  without a version the template's `../blooder` path dep is kept.
  `$BLOODER_MODULE_DIR` > `custom.mk BLOODER_PATH` > `../blooder`
  > Blood package cache resolves the blooder source for tooling.
- Android is arm64-v8a only (no Blood `android-x64` target yet).
- macOS staticlib/xcframework is best-effort (Blood 0.0.25's
  staticlib C compile needs the MacOSX15.sdk sysroot); the dylib
  always builds.
- Scaffold is backend-only (`_template/_blood`); run `flutter
  create` (prepare does it when `pubspec.yaml` exists) for the
  Dart app shell.
- No spinner; task lines print on completion.
