# Rivals Skin Changer

A Windows app for Marvel Rivals that shows the skins, emotes and MVPs you want on the ones
you own, and manages your mods.

## What it does

- **Skin swaps:** equip a skin you own and see another skin of the same hero: model,
  effects, animations, sounds and voice lines, each part optional. Swaps are built from the
  skin as it looks with your mods, so a mod on the shown skin comes along.
- **Emote and MVP swaps:** play one emote or MVP in place of another, including emotes
  every hero has and (experimental) other heroes' emotes.
- **Mod manager:** install mods from files or Nexus Mods links, turn them on and off, keep
  profiles, see which mods change the same files, and repair mods a game update broke.
- **Crash helper:** after a game crash, shows the error and which mod or swap it points at.
- **3D view:** any skin as the game loads it (with your mods, with only your swaps, or the
  game's own), playing its lobby idle or any of the hero's emotes. Parts list, glow,
  pictures.

## Download

Get `Rivals-Skin-Changer.exe` from the
[latest release](https://github.com/d-pacarada/Rivals-Skin-Changer/releases/latest). It's
one portable file: put it anywhere and run it. The exe isn't code-signed, so Windows
SmartScreen may warn the first time; each release also lists the file's SHA-256 checksum.

## Requirements

- Windows 10 or 11 (64-bit), with the Microsoft Edge WebView2 runtime (built into
  Windows 11).
- Marvel Rivals.
- Sound and voice swaps, and some mods, need
  [Project Galacta](https://www.nexusmods.com/marvelrivals/mods/12806), the community mod
  loader. The app links to it rather than shipping it.

## Building

Needs [Go](https://go.dev/dl/) 1.24 or newer. Double-click `build.bat`, or run:

```
go mod tidy
set CGO_ENABLED=0
go build -trimpath -ldflags "-H windowsgui -s -w" -o "Rivals Skin Changer.exe" .
```

The first build downloads the dependencies.

## Releasing

Publish a release on GitHub with a tag like `v61`. The release workflow
(`.github/workflows/release.yml`) checks the code, builds the exe with that version number
and attaches it to the release with its checksum.

## Layout

| Path | What's there |
| --- | --- |
| `*.go` | The app (one Go package): see the table below |
| `assets/ui/index.html` | The app's window (one page, built into the exe) |
| `assets/data/` | Built-in hero, skin and colour-variant names |
| `assets/retoc/` | retoc, which reads and writes the game's files (unpacked at start) |
| `rsrc_windows_amd64.syso` | The app icon, built for Windows |
| `.github/workflows/` | Builds the exe for each GitHub release |

| Files | Area |
| --- | --- |
| `server.go`, `state.go`, `plat_*.go`, `titlebar_windows.go` | App window, local API, settings |
| `engine.go`, `effects.go`, `showactors.go`, `stems.go` | Skin swaps, their effects and lobby looks, mod file names |
| `emoteswap.go`, `mvp.go`, `mvpending.go`, `skeletonfit.go` | Emote and MVP swaps |
| `soundswap.go`, `soundbank.go`, `soundmod.go`, `wwise.go` | Sound and voice swaps |
| `mods.go`, `modfix.go`, `importfix.go`, `gameupdate.go`, `skelcheck.go`, `held.go` | Mod manager and repairs |
| `nexus.go`, `nxm*.go` | Nexus Mods |
| `crash.go` | Crash helper |
| `preview.go`, `dye.go`, `texture.go`, `anim.go`, `acl.go` | 3D view: models, materials, animations |
| `iostore.go`, `zen*.go`, `legacy*.go`, `pakfile.go`, `uasset.go`, `oodle*.go`, `patch.go` | The game's file formats |
| `gameinfo.go`, `portraits.go` | Names and pictures read from the game |
| `blake3.go`, `cityhash.go` | Hashes the game's files use |

## Licence

MIT, see `LICENSE`.

## Credits

- [retoc](https://github.com/trumank/retoc) by Truman Kilen and Archengius (MIT, see
  `assets/retoc/LICENSE`).
- [go-webview2](https://github.com/jchv/go-webview2) and
  [go-winloader](https://github.com/jchv/go-winloader) by jchv.
- The animation decoder reads the format of the
  [Animation Compression Library](https://github.com/nfrechette/acl) by Nicholas Frechette.

Not affiliated with NetEase or Marvel. Mods change game files; game updates can break them.
