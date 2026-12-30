# lakeview-export

`lakeview-export` is a command line tool that downloads your whole [Lakeview](https://withlakeview.com) library to your own disk: every original, the files you uploaded, the captions and other files Lakeview made, and each video's details. Stop it whenever you like and run it again to go on where it stopped. Every file gets a SHA-256 checksum, so you can check the copy later.

## Requirements

- macOS, Linux or Windows, on Intel or ARM
- A Lakeview API token with the `videos:read` and `operations:read` abilities, made in the Lakeview dashboard
- Go 1.24 or newer, only to install with `go install`

## Install

Download the archive for your system from the [releases page](https://github.com/withlakeview/lakeview-export/releases), check it against `SHA256SUMS`, unpack it and put `lakeview-export` on your `PATH`. The macOS builds are not notarized: if macOS refuses to open the tool, run `xattr -d com.apple.quarantine lakeview-export` once, or allow it under System Settings > Privacy & Security.

Or, with Go installed:

```sh
go install github.com/withlakeview/lakeview-export@latest
```

## Quick start

```sh
export LAKEVIEW_TOKEN='<your API token>'
lakeview-export download --to ~/lakeview-backup
lakeview-export verify ~/lakeview-backup
```

`download` asks Lakeview for an export of the whole library, waits while Lakeview lists the files, then downloads them straight from storage, four at a time. `verify` reads every file again and compares it with `SHA256SUMS`.

## Guide

### Download

| Flag | |
|---|---|
| `--to <folder>` | Where to put the export. Default `lakeview-export`. |
| `--renditions` | Also download the encoded renditions. They are large, and Lakeview can rebuild them from the original. |
| `--parallel <n>` | How many files to download at once. Default 4. |
| `--new` | Start a new export instead of resuming the saved one, for a library that changed since. Video details are read again; files already downloaded are kept. |

The token is read only from `LAKEVIEW_TOKEN`, never from a flag, so it does not show in the process list. `LAKEVIEW_URL` points the tool at another Lakeview address; the default is `https://withlakeview.com/api`.

### Resume

If the download stops (Ctrl-C, a dropped connection, a closed laptop), run the same command again. Finished files are skipped and a half-downloaded file goes on from where it stopped. Download links expire after an hour; the tool fetches fresh ones by itself.

### What you get

```
lakeview-backup/
  files/              every file, under the name Lakeview stores it
  metadata/<id>.json  each video's details (title, description, fields, ...)
  export.json         files by video, file types and reasons for skipped files
  SHA256SUMS          a checksum for every file in files/
```

The originals and the files you uploaded always come. Captions, transcripts, posters and the other files Lakeview made come too.

### Check a copy

`lakeview-export verify <folder>` checks every file against `SHA256SUMS`, for example after moving the copy to another disk. It prints each problem, then a count, and exits 1 if it found any. `sha256sum -c SHA256SUMS` in the folder does the same. While downloading, each file is also compared with the checksum storage keeps, where storage has one (files uploaded in one piece).

## Errors and retries

If Lakeview skips processed files, `download` prints one line per affected video. The `skipped` list in `export.json` records each video ID, title and reason. These skips do not change the exit code. They are Lakeview's settled answer. For example, an archived video has no renditions, but you still get the originals and uploaded files you requested. Running again cannot change them, and a scheduled backup that ended with code 1 on every run for them would hide the failures that need you.

- **Calls to the Lakeview API** are tried again after a rate limit (429), a server error (5xx), a dropped connection or a 409 that says the same request is still in progress, up to 5 times. After a 429 the tool waits the number of seconds in `Retry-After`, or 10 seconds without one.
- **File downloads from storage** go on from where they stopped after a dropped connection, a timeout (408), a rate limit (429) or a server error (5xx). After 3 retries without progress, the run stops. An expired download link is replaced with a fresh one.
- **Files that leave the export** may belong to a video that was deleted, taken down or replaced. When the tool reads the export again for fresh links, it removes partial downloads for files no longer listed and downloads any new files. If the new read lists the video as skipped instead, it counts as one of Lakeview's skips above.
- **If a video is replaced during a download**, files from the old edition that finished downloading before the refresh stay in the folder. If a replacement file has the same name but different content, the tool keeps the old content. If you need only the new edition, download again into a new folder.
- **A storage 404** makes the tool read the export again. If Lakeview no longer lists the file, the tool leaves it out. Otherwise the tool tries the fresh link once. After a second 404, it lists the file as missing and keeps the partial download.
- **Video details** are left out if Lakeview answers 404.
- **Refused files and video details** are skipped too. This includes a storage 403 after two fresh links, other storage refusals such as 400 or 410, and a 4xx when reading a video's details (except 401, 404 and 429). The tool keeps each refused file’s `.part` file so the next run can resume it.
- **A checksum mismatch** makes the tool discard the partial file and continue with the other files. The run exits with code 1. Run the same command again to download the file from the start.
- **A saved export that failed, was cancelled or is gone** is replaced with a new export by itself.

Even if an error stops the run, the tool lists each affected video once with its title and the reasons. The tool still exits with code 0 if the only omissions are files that left the export or video details that returned 404. If any files are missing or anything was refused, the tool exits with code 1. For missing files, the tool tells you to run again with `--new` to list the library afresh. For refusals, run the same command again. Finished files are skipped either way.

A 401 stops the run, as does an error re-reading the export, a disk error, an unsafe name, or a network or server error that persists after retries. These errors exit with code 1. If Lakeview refuses the token, make a new one with both abilities and set `LAKEVIEW_TOKEN` again. A usage mistake or a missing `LAKEVIEW_TOKEN` exits with code 2.

## Versioning and support

Releases follow [Semantic Versioning](https://semver.org) and are listed on the [releases page](https://github.com/withlakeview/lakeview-export/releases). `lakeview-export version` prints the version you have; a build made with `go install` prints `dev`.

Report a bug or ask a question in [GitHub issues](https://github.com/withlakeview/lakeview-export/issues). For your Lakeview account, write to support@withlakeview.com.

Building on Laravel? The [Lakeview PHP SDK](https://github.com/withlakeview/lakeview-php-sdk) has its own export downloader.

## Documentation

- Exporting your library: [withlakeview.com/docs/guides/analytics-and-export](https://withlakeview.com/docs/guides/analytics-and-export)
- API reference: [withlakeview.com/docs/api](https://withlakeview.com/docs/api)
- All docs: [withlakeview.com/docs](https://withlakeview.com/docs)

## Development

```sh
lefthook install   # once per clone
go test ./...
```

Each pull request that is ready for review runs gofmt, `go vet` and `go test -race` on GitHub (`.github/workflows/ci.yml`). `main` requires that check before a merge. `git push` checks only the formatting.

Maintainers release from a clean checkout of `main` with `scripts/release.sh <version>`. It runs the checks, builds the archives and `SHA256SUMS`, and creates the GitHub release and its tag.

## Licence

MIT. See [LICENSE](LICENSE).
