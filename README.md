# Downpour

A download manager for your own computer. It fetches each file over several connections, and it can pause, resume and continue after a lost connection or a power cut.

## Start it (Windows)

1. Get `Downpour-Windows.zip` (see "Build it yourself" below), unzip it and double-click `Downpour.exe`.
2. Windows may say "Windows protected your PC", because the program isn't signed by a registered company. Click **More info**, then **Run anyway**.
3. Click **Connect browser** in the window and follow the three steps. After that, downloads you click in Chrome or Edge go to Downpour.

Closing the window doesn't stop your downloads. Double-click `Downpour.exe` to see it again, or use **Quit Downpour** to stop it.

## Good to know

- Copy any download link and press Ctrl+V in the window to add it.
- If a link expires partway, use **New link** to paste a fresh one and keep what you already have.
- **Settings** has a speed limit and a schedule, for example to download only on a night data bundle.
- To grab a video from a page, press play, then click the Downpour button in the browser's toolbar.
- It can't download from Netflix, YouTube and similar sites, which stream protected video or send it in small pieces instead of as one file.
- Download only what you have the right to.

## Build it yourself

Needs Go 1.24 or newer. Run `./build.sh`; the results go to `dist/`. Run the tests with `go test -race ./...`.
