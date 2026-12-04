# Architecture

This document describes how player2 is put together: package boundaries, data flow,
concurrency, the playback pipeline, CUE handling, persistence, and the TUI command
model. For user-facing behavior see [README.md](README.md); for agent rules see
[AGENTS.md](AGENTS.md).

## Goals and constraints

player2 is a single-process Linux terminal application with these invariants:

- Filesystem-first navigation. There is no library index, database, daemon, or
  client/server split.
- Local files only. No network calls; FFmpeg is restricted to file input.
- Broad format support comes from FFmpeg. The application discovers files by
  extension and delegates decoding and metadata to `ffmpeg`/`ffprobe`.
- Valid CUE sheets and M3U/M3U8 playlists are first-class virtual folders: CUE
  tracks and playlist entries can be browsed, previewed, and queued
  independently.
- The audio path is isolated behind interfaces so the UI and queue never depend on
  a specific decoder or output backend.
- v1 does not promise gapless playback. A new FFmpeg process is started per queue
  item and per seek.

Explicit non-goals: library indexing, tag editing, lyrics, cover art, MPRIS,
ReplayGain, scrobbling, mouse support, remote control, and Windows/macOS.

## System context

```text
                    keyboard / terminal
                           │
                           ▼
┌────────────────────────────────────────────────────────────┐
│ cmd/player2                                                │
│  config/XDG → startup checks → dependency construction     │
└──────────────────────────────┬─────────────────────────────┘
                               │
                               ▼
┌────────────────────────────────────────────────────────────┐
│ internal/tui (Bubble Tea v2)                               │
│  browser pane ── library.Scanner ── cue + meta             │
│  playlist pane ── queue.Queue                              │
│  prompts/keymap/styles                                     │
│  tea.Cmd: scan, probe, restore/save, playlist I/O, play    │
└───────────────┬──────────────────────────────┬─────────────┘
                │ queue.Item / transport        │ queue.Snapshot
                ▼                               ▼
┌──────────────────────────────┐   ┌─────────────────────────┐
│ internal/player              │   │ internal/store          │
│  engine + events             │   │  versioned JSON, atomic │
└──────────────┬───────────────┘   └─────────────────────────┘
               │ PCM
               ▼
┌──────────────────────────────┐
│ internal/audio               │
│  Decoder → Ring → Sink       │
│  ffmpeg subprocess / malgo   │
└──────────────────────────────┘
```

## Package map and boundaries

| Package | Owns | May import |
|---|---|---|
| `cmd/player2` | CLI, startup, wiring, shutdown | everything below |
| `internal/xdg` | XDG path resolution | stdlib |
| `internal/config` | defaults, TOML, key-action vocabulary | xdg (indirectly via loader) |
| `internal/cue` | CUE parsing/validation/path resolution | stdlib, x/text |
| `internal/meta` | `ffprobe` invocation, tag/codec/duration parsing, cache | stdlib |
| `internal/library` | directory listings, CUE/playlist virtual folders, `Walk` | cue, meta |
| `internal/queue` | queue model, IDs, shuffle/repeat, snapshots | stdlib |
| `internal/playlist` | M3U read/write, CUE extension | queue, cue |
| `internal/store` | tabbed queue and bookmark JSON persistence and queue pruning | queue |
| `internal/audio` | decoder/stream/sink interfaces, registry, PCM ring | stdlib |
| `internal/audio/ffmpeg` | subprocess decoder | audio |
| `internal/audio/malgo` | miniaudio output sink | audio, malgo |
| `internal/player` | playback engine, stream lifecycle, events | audio, queue |
| `internal/tui` | Bubble Tea model, panes, prompts, keymap, styles | config, library, meta, player, playlist, queue |
| `internal/integration` | real-FFmpeg E2E tests with fake sink | all relevant lower packages |

The `internal/audio` package deliberately does not import its FFmpeg or malgo
subpackages. `internal/config` does not import the TUI; the key-action vocabulary
lives in config so both validation and the TUI keymap share one closed set.

## Startup and shutdown

`cmd/player2/main.go` performs:

1. Parse `player2 [directory]`, `--config PATH`, `--debug`, `--version`,
   `-h`/`--help`.
2. `--version` exits before config, FFmpeg, or audio checks.
3. Resolve the debug log path (`<StateDir>/player2.log`, dir `0700`, file `0600`)
   and load config with `config.Load`.
4. Resolve the start directory: CLI directory (must be an existing directory) →
   config `start_dir` (fallback to cwd if missing/invalid, with a debug note) →
   cwd.
5. Verify the configured `ffmpeg` and `ffprobe` binaries are executable.
6. Construct:
   - `meta.NewFFProbe(cfg.FFprobeBin)`
   - `audio.NewRegistry()`, register `audio.DefaultAudioExtensions()` plus
     `cfg.ExtraAudioExtensions` with `ffmpeg.New(cfg.FFmpegBin)`
   - `library.New(...)` using the registry's extension list
   - `malgo.New()`
   - `player.New(registry, sink, Options{SampleRate, Channels: 2, BufferSeconds})`
   - `store.New(<StateDir>/queue.json)`
   - `store.NewBookmarks(<DataDir>/bookmarks.json)`
7. Call `tui.Validate` (keymap validation), then `tui.New` (which loads the
   bookmark list), then `tea.NewProgram(model).Run()`.
8. On exit, flush the latest queue and bookmark state through their save mutexes,
   close the player (which closes the sink), and return a non-zero status if a
   flush, close, or program error occurred.

`tui.New` applies the configured volume to the player before the first frame.

## Playback pipeline

### Decoder abstraction

`internal/audio` defines:

```go
type Request struct {
    Path       string
    Start      time.Duration
    SampleRate int
    Channels   int
}
type Stream interface { io.ReadCloser }
type Decoder interface { Open(ctx context.Context, req Request) (Stream, error) }
```

`audio.Registry` maps lowercase extensions (with a leading dot) to a `Decoder`.
It implements `Decoder` itself, so the player can use it directly, and also offers
`OpenPath(ctx, path, start)` with default 48000 Hz/stereo. Registration is
case-normalized, last-registration-wins, and `Extensions()` returns a sorted deduped
list.

All path handling passes through `audio.LocalPath`: plain local paths and Windows
drive-like paths are accepted; `file://` is normalized when the host is empty or
`localhost`; other schemes and remote `file://` hosts are rejected before any
process starts.

### FFmpeg subprocess

`internal/audio/ffmpeg.Decoder` runs:

```text
ffmpeg -hide_banner -loglevel error -nostdin -protocol_whitelist file
       -ss <seconds> -i <path> -map 0:a:0 -vn -sn -dn
       -f s16le -acodec pcm_s16le -ar <rate> -ac <channels> pipe:1
```

No shell is involved; the path is one argv element. The decoder:

- Uses `exec.CommandContext` and validates the path before starting.
- Sets `SysProcAttr{Setpgid:true, Pdeathsig:SIGKILL}` and custom context
  cancellation so the whole process group dies, not only the direct child.
- Captures bounded stderr for actionable error messages.
- Wraps stdout in a `Stream` whose `Close` is idempotent, kills the process group,
  waits exactly once, and leaves `ProcessState` populated. A SIGKILL is treated as
  expected only when the stream is being closed or its context is done; an
  external kill is surfaced as a decode error.
- Reports `ctx.Err()` after cancellation/timeout instead of a clean EOF.

### PCM ring

`internal/audio.Ring` is a byte-oriented fixed-capacity circular buffer guarded by
a `sync.Cond`:

- `Write` blocks while full and completes across wrap-around.
- `Read` never blocks, copies available audio, and zero-fills the rest.
- `Abort` wakes blocked writers; `Reset` clears data/counters and the aborted
  state; `Close` makes writes fail and reads safe.
- `Written` counts accepted bytes. `Consumed` counts only bytes actually taken
  from buffered audio, **not** zero-filled underrun silence. Playback position is
  therefore not advanced by underruns or startup silence.

The player creates one ring with capacity `rate × channels × 2 × buffer_seconds`.
Pause is implemented by stopping sink consumption, so `Consumed` and the displayed
position freeze without discarding queued audio.

### Output sink

`internal/audio/malgo.Sink` implements `audio.Sink`:

```go
type Sink interface {
    Start(ring *Ring, rate, channels int) error
    SetPaused(bool)
    SetVolume(float64)
    Close() error
}
```

It configures miniaudio playback with `FormatS16`, the requested rate/channels,
and the default output device. The callback:

- Outputs silence and consumes nothing while paused.
- Reads the ring, applies a short linear gain ramp to avoid clicks, and clamps
  volume to 0..1.
- Uses atomics/mutexes so pause/volume changes from the UI are race-free.
- Is allocation-free in steady state.

`Start` twice returns an error; `Close` is idempotent. Pause/volume set before
start are retained. The expensive device-init path is gated by
`PLAYER2_TEST_AUDIO=1` in tests; the gain/pause/render processor is tested without
a device.

### Player engine

`internal/player.Player` owns one ring, one monitor goroutine for its lifetime, and
one decoder goroutine per stream. Its public surface:

```go
Play(item queue.Item) error
Pause() / Resume() / TogglePause()
Stop()
SeekBy(delta time.Duration) error
SetVolume(percent int)
Status() Status
Events() <-chan Event
Close() error
```

Key semantics:

- `Play` stops the previous stream, resets the ring, opens the decoder at
  `item.Start`, installs a new stream generation, starts the decoder goroutine,
  unpauses the sink, and sets state playing. A Play-time Open error is returned and
  stored in `Status.Err`; it is not also emitted as an event.
- The decoder goroutine only reads and writes the ring; it never calls control
  methods that take the player's control mutex. EOF/error results are recorded and
  its `done` channel is closed.
- The monitor ticks every 10 ms. It derives position from
  `streamBase + bytesToDuration(ring.Consumed())`, emits `finished` when the
  logical duration is consumed or when the decoder is done and the ring is drained,
  and emits `error` on unexpected decoder failure. It never auto-advances a queue.
- The final position is recomputed after confirming the ring is drained, so a tail
  drained between sampling and completion cannot under-report the track end.
- `SeekBy` clamps the target to the known duration, stops the old stream, reopens
  the decoder at `item.Start+target`, preserves pause/playing state, and sets
  `streamBase=target`. A seek to the end finishes through the monitor.
- `Stop` retains the item but resets position and state. `Close` is idempotent and
  closes the event channel only after the monitor and decoder have stopped.
- `Event` carries `Type` (`finished`/`error`), `Err`, `ItemID`, and the stream
  `Generation`. The TUI uses both identity fields to ignore events from a
  stream that is no longer current.

Stream lifecycle ordering is important: cancel/close the old stream, wait for its
decoder `done`, then Abort/Reset the ring. This prevents a writer still blocked in
`Write` from injecting previous-track PCM into the next stream.

## Library and CUE model

### CUE parser

`internal/cue` parses `FILE`, `TRACK`, `INDEX`, `TITLE`, `PERFORMER`, `SONGWRITER`,
`PREGAP`, `POSTGAP`, `FLAGS`, `REM`, and `CATALOG`, ignoring unknown directives.

- Encoding: UTF-8, UTF-8 BOM, UTF-16 LE/BE BOM, then the configured fallback
  (default Windows-1252 via `x/text`).
- Paths: relative to the sheet, absolute, Windows backslashes, and case-insensitive
  filename fallback. Remote schemes and remote `file://` hosts are rejected.
- Track start is `INDEX 01`; a track without it is an error. Times within a file
  must be strictly increasing.
- `INDEX 00` is pregap and does not become the start; it effectively belongs to
  the previous track.
- `Resolve(DurationFunc)` computes each track's end: the next track's `INDEX 01` in
  the same file, or the file duration for the last track.
- Multi-file sheets are supported. `AllTracks()` flattens them in order.
- `ParseError` carries a 1-based line number. Input is capped at 4 MiB.

### Scanner and virtual folders

`internal/library.Scanner` reads one directory or walks a tree. It detects audio
extensions (case-insensitive), `.m3u`/`.m3u8`, `.cue`, directories, and symlinks.

A CUE is treated as valid only when:

1. It parses.
2. It has at least one track with `INDEX 01` (parser-enforced).
3. Every referenced `FILE` exists and is a regular file.
4. Every required duration probes successfully and is positive.
5. `Sheet.Resolve` produces sane ranges.

A valid CUE becomes `KindCueDir` named `base(cue).cue/` (for example `Album.cue/`)
with `Path`/`CuePath` pointing at the sheet. Audio files referenced by any valid
CUE in the same directory are hidden from that listing. Multiple valid CUEs may
share one audio file; each folder appears and the audio is hidden once.

An invalid CUE becomes `KindInvalidCue` with the error attached and hides nothing,
so the underlying audio remains visible and playable.

`ReadCue` returns one `KindCueTrack` entry per track: display name
`NN. Title — Performer` with sheet/performer fallbacks, `Start`, `Duration`, and
metadata (title, artist, album, track number). `ResolveCueTrack(ctx, cuePath, n)`
treats `n` as the sheet `TRACK` number.

A `.m3u`/`.m3u8` file becomes `KindPlaylist`, a virtual container named
`base(file)/` whose `Path` is the playlist file itself. A playlist folder hides
nothing: the audio it references stays visible in the surrounding listing. Its
contents come from `playlist.Load` in playlist order; missing entries are skipped
and counted for the status line. A resolvable CUE reference becomes a
`KindCueTrack` entry, otherwise the whole-file entry is kept.

`Walk` returns playable entries only (audio + CUE tracks), expands CUE folders in
place, skips playlist folders without expanding them, follows symlinks only when
configured, and uses resolved real paths to skip cycles and duplicate subtrees.

## Queue and persistence

### Tabbed queue model

The playlist pane has ten independent queues, indexed `0`–`9`. The model keeps
one `queue.Queue` per tab plus the visible tab index and the sounding tab index.
Each queue has the full single-queue surface: items, current item, shuffle,
repeat, and stable item IDs starting at 1. IDs are unique only within a tab.

`queue.Item` is the unit of playback:

```go
type Item struct {
    ID       uint64
    Path     string
    CuePath  string
    CueTrack int
    Start    time.Duration
    Duration time.Duration
    Title, Artist, Album string
    TrackNo  int
}
```

IDs are assigned by the queue and remain stable across moves/removals/updates.
`queue.Current` is the playback current item; it is distinct from the TUI
playlist selection. `Next(auto)` honors repeat-one only for automatic advance;
manual next/prev ignore it. Repeat-all wraps. Shuffle is a precomputed order of
item IDs with a deterministic injected RNG for tests; append/remove repair it.

`Snapshot` is `{Items, Current, Shuffle, Repeat}` with JSON tags. `Restore`
validates the snapshot, assigns fresh IDs, clamps/validates current, and rebuilds
shuffle order. It leaves the queue unchanged on error. `TabSnapshot` embeds a
`Snapshot` and adds the tab's optional display name for persistence.

### Store

`internal/store.Store` reads/writes:

```json
{"version":3,"active_tab":0,"tabs":[
  {"name":"Jazz","items":[...],"current":0,"shuffle":false,"repeat":0},
  ...
]}
```

- `LoadTabs` returns `(active, tabs, skipped, err)` and `SaveTabs` writes the
  same shape using `queue.TabSnapshot`. A version 1 file is read as one unnamed
  tab at index 0 and version 2 files as unnamed tabs. Older binaries cannot read
  version 3.
- Missing file → active tab 0 and no snapshots, no error.
- Corrupt JSON/unsupported version/more than ten tabs → error.
- Load prunes items whose audio or CUE path is missing/not a regular file in
  every tab, returns the total skipped count, and preserves each tab's current
  item by ID where possible. An out-of-range active index clamps to 0.
- Save creates the parent (`0700`), writes a same-directory temp file with mode
  `0600`, syncs, and renames over the destination. Failures clean up the temp.
  The whole tab set is rewritten; there is no per-tab file.

### Bookmark store

`internal/store.Bookmarks` reads/writes the separate global bookmark file:

```json
{"version":1,"paths":["/home/alex/Music","/home/alex/Downloads"]}
```

- `Load` returns paths in insertion order. A missing file yields an empty list;
  empty paths and exact duplicates are dropped. Unlike queue restore, missing
  directories are retained so they remain visible and removable.
- `Save` rewrites the whole list atomically using the shared queue/bookmark
  temp-file writer (`0700` directory, `0600` file).
- Corrupt JSON and unsupported versions are errors. The TUI reports a load error
  in the status line, starts with an empty list, and blocks bookmark mutations
  and writes so the unreadable file is never replaced by an in-memory list. A
  save failure leaves the in-memory list dirty for the exit flush to retry.

### TUI persistence and restore ordering

- `Model.Init` starts an async `store.LoadTabs` when `restore_queue` is true and a
  store is configured.
- Restore validates every tab into a fresh queue before installing any of them.
  Missing tabs are padded with empty snapshots and unnamed tabs. Names are
  trimmed and stripped of control characters before display. The saved active
  index selects the visible tab. Nothing auto-plays after restore.
- `restorePending` is true from construction until a restore succeeds. While true,
  `saveQueue` and `FlushQueue` do not write, so startup cannot overwrite a valid
  tab set with empty in-memory queues.
- A real item/current mutation in any tab bumps a queue epoch and clears
  `restorePending`; a late restore result is dropped with a status message.
  Shuffle/repeat changes and tab switches do not count as queue replacement.
- Saves are single-flight and coalescing: one save in flight at a time, with a
  `saveDirty` flag for a newer full tab snapshot. `saveMu` serializes TUI saves
  with the exit `FlushQueue`.
- Exit calls `FlushQueue` before/alongside `Player.Close`; a pending restore keeps
  the file untouched.
- Bookmark saves use the same single-flight/coalescing shape with a separate
  mutex and flush. A clean bookmark list is not rewritten at exit; a failed save
  stays dirty so `FlushBookmarks` can retry. A save queued before the flush skips
  after it to avoid overwriting the exit snapshot.
- Entering the bookmark view bumps the browser generation, so an in-flight
  directory load cannot install rows underneath it. Opening a bookmark clears
  the browser navigation stack; closing the list restores the saved location.

## Playlists

`internal/playlist` reads and writes M3U/M3U8 text:

- UTF-8 BOM, LF/CRLF, blank lines, comments, `#EXTINF`, relative paths.
- Relative paths resolve against the playlist directory. `file://` is normalized;
  remote schemes and remote hosts are rejected.
- `#EXT-X-PLAYER2-CUE:cue=<url-escaped-path>;track=<number>` attaches to the next
  audio path line. The audio path remains the whole-file path for other players.
- On load, a CUE reference is validated with `cue.ParseFile` and the requested
  track must exist. Resolution failure clears the CUE fields and keeps the
  whole-file entry. The TUI additionally verifies media via `ResolveCueTrack` and
  falls back to the whole file if needed.
- On write, CUE tracks emit the extension line and the audio path. Paths are
  relative to the playlist when possible. Relative paths beginning with `#` or
  carrying significant leading/trailing whitespace get a `./` prefix so they do
  not reload as comments and survive whitespace handling.
- Writes are atomic (temp + rename) and reject paths containing newlines.

When a resolved CUE playlist item is queued, the sheet's `Start`/`Duration` are
authoritative; EXTINF is display metadata only. Missing files are skipped and
reported in the status line.

The TUI presents each playlist file as a virtual folder backed by the same
`playlist.Load` loader used for queue addition, so browsing and adding agree on
playlist order, CUE resolution, and skipped entries.

## TUI architecture

### Model and layout

`internal/tui.Model` is a Bubble Tea v2 model:

```go
Init() tea.Cmd
Update(tea.Msg) (tea.Model, tea.Cmd)
View() tea.View
```

`View` sets `AltScreen` and the `player2` window title. The fixed layout is:

- one header row (now-playing, position/duration, volume, repeat/shuffle),
- a two-pane body (browser left, playlist right),
- a two-row footer (status/progress bar and key hints).

The playlist pane's first row is its tab strip: ten fixed slots, the visible
tab bracketed, the sounding tab marked with `▶`, and empty tabs dimmed. When the
visible tab has a name, the next row shows that name; only the active tab's name
is ever displayed. The remaining rows are the visible tab's items, so the name
row reduces the queue view by one row.

The model distinguishes the **visible tab** (what the playlist pane edits) from
the **sounding tab** (which queue owns the player's stream). Switching tabs
only changes the visible tab. `playbackTab` is -1 when no queue owns the
stream; it is set when a Play result confirms the new stream started, and
explicit stop, Play failure, and end-of-queue clear it. `playbackGen` records
the player stream generation so events from a replaced stream are ignored.

Minimum terminal size is 60×10; below it the view renders a clear “terminal too
small” message. Rendering builds plain, width-checked rows with
`ansi.StringWidth`/`ansi.Truncate`, then applies styles, so Unicode and hostile
filenames cannot overflow or inject control sequences. Every color role is
configurable through the `[colors]` table and fed into `Styles`; `background` is
applied to the terminal through `View.BackgroundColor` so it covers the whole
screen, including areas after nested style resets.

### Browser

- Navigation stack stores path, selected index, offset, and the container kind
  (`KindDir`, `KindCueDir`, or `KindPlaylist`). Backspace restores the prior
  selection/offset/container; with no history it moves to the filesystem parent,
  selecting the directory just left. At `/` it is a no-op.
- Directory, CUE, and playlist folder loads are async with a generation counter;
  the loader branches on the container kind. Stale results are ignored; the
  previous listing is cleared when the destination changes so actions cannot
  target stale rows. Loading blocks open/add actions.
- `/` enters an incremental, case-insensitive substring filter. Printable keys edit
  the query; Up/Down/PgUp/PgDn/Home/End move within filtered rows; Enter accepts and
  keeps the filter; Esc clears it. Navigation clears the filter; rescan preserves
  it.
- `a` adds the selection: directories recursively, CUE folders through their
  tracks, playlist folders through `playlist.Load`, and a single audio file or
  CUE track appended.
- `A` adds the whole current location recursively; inside a playlist folder it
  adds that playlist's entries.
- `R` rescans, trying to keep the selected entry by identity.
- Enter on a directory, CUE folder, or playlist folder descends into it. Enter on
  an audio file or CUE track starts a preview of the playable rows in the visible
  listing, beginning at the selection. It never changes the queue, its current
  item, shuffle/repeat, or the saved queue file; `a`/`A` remain the only browser
  queue mutations.
- Shift+Enter is an alias for the same preview action. A preview session keeps a
  private `queue.Queue` over the playable rows in the visible listing, starts at
  the selected row, advances on `finished`, and copies the visible tab's current
  shuffle/repeat at start and on every advance. With repeat off it stops after
  the last item and reports `preview finished`. Queue events and next/previous
  are ignored while it is active, and preview metadata probes update only the
  preview state. Each previewed track gets a fresh ID from the top of the uint64
  range so it cannot collide with queue IDs, and nothing about the preview is
  persisted.
- The previewing row is marked with `▶ ` and the playing style unless it is
  selected, which keeps selection styling. The marker clears when the browser
  shows a listing other than the one that started the preview.
- Browser CUE-track rows show `NN. Title — Performer` and the sheet duration,
  right-aligned and width-safe. Sheet metadata follows the romaji toggle.
- `Ctrl+R` (`toggle_romaji`, configurable) is a global, session-only display
  toggle. It romanizes hiragana and katakana in playlist rows, browser tag-mode
  rows, CUE-track labels, and the now-playing header. Kanji, Latin text, and
  unknown characters pass through unchanged. Filenames, filename fallbacks,
  prompts, status messages, and the track-info window stay original. Filtering
  matches both original and romanized labels, and the status line adds a
  `[ROMAJI]` marker while active.
- `t` toggles plain audio rows between filenames and embedded tags
  (`toggle_tags`, configurable): `NN. Title — Album — Artist`, with missing
  components omitted and a filename fallback. Tag rows reserve the right edge
  for the probed duration, showing `--:--` until it is known; filename mode
  shows no duration. Tag mode probes entries lazily through the shared
  `ffprobe` cache and concurrency limit; the status line carries a
  `[FILENAME]`/`[TAG]` indicator. Directories, playlists, and CUE folders keep
  their filename labels; CUE-track labels are covered above.
- Invalid CUEs show their error in the status line and never play.

### Playlist and transport

- Playlist rendering shows the tab strip, an optional active-tab name row, then
  the visible tab's current marker, selection, title/artist, CUE track number,
  right-aligned duration, and scroll offset. Each tab remembers its own selection,
  scroll offset, and filter; body-row calculations account for the active tab's
  name.
- `/` filters the visible tab by a case-insensitive substring of the displayed
  title/artist, matching both original and romanized forms. Selection and scroll
  offsets index the filtered rows; open,
  remove, and move map the selected row back to its queue index, and move steps
  to the adjacent visible row. Filtering never changes playback, next/previous,
  or automatic advance. Enter keeps the filter, Esc clears it, queue
  replacement/clear and restore reset it, and `g` clears a filter hiding the
  current item. The tab strip carries `/query` while editing and `[query]` when
  accepted; a non-empty queue with no matches shows `No matches`.
- `T` (`name_tab`) opens a prefilled text prompt for the visible tab. Enter saves
  a trimmed name, an empty input clears it, and Esc cancels. The prompt captures
  the tab index when opened. Names persist through the same coalesced queue save
  as queues and are never written to M3U files.
- Queue replacement/restore selects the active tab's current item. Manual and
  automatic advance move a tab's selection only when it was already on the
  previous current item.
- Add/remove/move/clear/save and selection movement act on the visible tab.
  Entering browser folders changes only the browser; `a`/`A` append to the visible
  tab. Preview playback uses the same serialized transport chain but is tracked
  separately: it has no sounding tab, ignores queue events, and never replaces the
  queue.
- Transport is global: pause/resume (or play the visible tab's current item when
  stopped), stop, next/prev, seek ±5s, volume ±5, mute, shuffle, repeat. While a
  sounding tab exists, next/previous and auto-advance operate on that tab even
  when another tab is visible. Explicit stop clears the sounding context, after
  which transport uses the visible tab. `g` switches to the sounding tab when
  needed and selects its current item.
- Removing the current item or clearing a tab stops playback only when that tab
  owns the sound (or no tab does); editing another tab leaves audio alone.
- Play/Seek/Stop are serialized through an in-flight + pending transport chain.
  This prevents concurrent Bubble Tea commands from acquiring the player mutex in
  the wrong order. Queue/current changes remain immediate; the next operation is
  dispatched only after the current one returns.
- Finished/error events are consumed through a `tea.Cmd` waiting on the player's
  event channel. Auto-advance happens only for a `finished` event whose `ItemID`
  matches the sounding tab's current item and whose stream `Generation` matches
  the last successful Play/Seek; equal IDs in other tabs are ignored. Events are
  also ignored while a transport operation is busy or pending, so a late event
  from the old stream cannot replace the user's new Play/Seek/Stop. Repeat-one
  replays the item, repeat-all wraps, repeat-off at the end stops advancing.
  Errors set a status error, prefixed with the tab number when the failing tab
  is not visible.
- The header's `R:`/`S:` labels describe the visible tab and gain a `(tab N)`
  suffix when a different tab owns the sound.
- Plain audio metadata is probed asynchronously for items lacking duration/title;
  CUE tracks are not probed. Probes are deduplicated by `(tab, item ID)` and path
  and bounded to four concurrent `ffprobe` processes per model. The active tab is
  probed on restore and on switch, so startup does not probe all ten queues.
- Switching tabs is a view-only operation and does not bump the queue epoch or
  schedule a save; exit flush persists the active tab.

### Prompts and keymap

- `?` opens a two-column help overlay built from the configured keymap, with
  scrolling when the full map does not fit; Esc closes it. The overlay is modal.
- `i` opens a read-only track-info window for the highlighted plain audio file
  (a browser `KindAudio` entry or a queue item without `CuePath`; CUE tracks are
  not supported yet). It shows the filename, absolute path, duration,
  container/codec, bitrate, sample rate, channels, bit depth, and every
  `ffprobe` tag. The window opens immediately with a loading line and fills from
  an asynchronous probe through the shared `ffprobe` cache; stale results are
  discarded. Up/Down/PgUp/PgDn/Home/End scroll, Esc or `i` closes, and
  `q`/Ctrl+C quit.
- `w` opens a text-input save prompt (Bubbles v2 `textinput`). The default
  `playlist.m3u` is a placeholder so typing replaces it; empty submit uses the
  default. Relative paths resolve against the browser directory (the CUE or
  playlist file's directory when inside one of those virtual folders). Existing
  targets require overwrite confirmation. The write itself runs in a `tea.Cmd`.
- Clear queue and overwrite use modal `[y/N]` confirmations. Only `y`/`Y` confirm;
  Enter, `n`, and Esc cancel.
- Keymap actions are a closed vocabulary defined in `internal/config`.
  `NewKeyMap` overlays partial config on defaults, rejects unknown actions,
  duplicate keystrokes, and empty keys, and is validated before program startup.
  `tab_0`…`tab_9` switch the visible tab and default to `alt+0`…`alt+9`; some
  terminal emulators intercept those keys, so all ten are rebindable.
- `?` help lists all ten tab actions; the footer hints stay compact.

## Configuration and XDG

- Config path: `<ConfigDir>/config.toml`, default `~/.config/player2/config.toml`.
- XDG variables must be absolute; otherwise fallbacks are `~/.config`,
  `~/.local/share`, `~/.local/state`. Helpers return per-app directories.
- Missing default config is fine; an explicit missing `--config` is an error.
- Unknown TOML keys, unknown `[keys]` actions, invalid volume/sample rate/buffer
  values are startup errors.
- `start_dir` expands `~` and environment variables.
- `ffmpeg_bin`/`ffprobe_bin` must resolve to executables at startup.
- `extra_audio_extensions` is appended to the built-in scanner/registry list.
- State: the tabbed queue JSON and debug log live under `<StateDir>`
  (`~/.local/state/player2`). The bookmark JSON is user data under `<DataDir>`
  (`~/.local/share/player2`).

## Security and failure handling

- Network isolation is layered: CUE/M3U/meta/audio path validators reject remote
  schemes and remote `file://` hosts; FFmpeg gets `-protocol_whitelist file`;
  `ffprobe` runs with the same whitelist; no application code performs HTTP.
- FFmpeg/ffprobe are invoked without a shell, with paths as single argv values.
- Decoder children run in their own process group and are killed as a group;
  `Pdeathsig` covers parent death. Close waits exactly once and captures stderr.
- Transport cancellation is distinguished from clean EOF. External SIGKILL is
  reported as an error, not a finished track.
- CUE validation is fail-visible: invalid sheets never hide audio. Missing media
  makes the sheet invalid rather than leaving a phantom folder.
- Queue and bookmark writes are atomic and serialize through their model save
  mutexes; startup restore cannot overwrite a valid tabbed file with empty
  queues.
- TUI event delivery is lossless during normal operation (the monitor blocks on a
  full buffer but is unblocked by Close).

## Testing strategy

- Package unit tests use real temp directories and fakes for decoder/sink/prober/
  player where process or device I/O would be nondeterministic.
- CUE tests cover pregaps, multi-file sheets, encodings, backslash paths,
  case-insensitive resolution, malformed/oversized input, and a fuzz target.
- Player tests cover pause/seek/stop/finish, unknown durations, decoder errors,
  rapid transport, event-buffer pressure, goroutine leaks, and the final-position
  drain race.
- Decoder tests exercise exact argv, process-group cleanup, cancellation, external
  kills, and real MP3/FLAC/Opus/ALAC decode when FFmpeg is available.
- The integration test generates real media with FFmpeg (FLAC required; MP3/Opus/
  ALAC when encoders exist), builds a CUE album, scans it with the real prober, and
  plays a CUE track through a fake sink. It requires no audio device.
- The malgo device test skips unless `PLAYER2_TEST_AUDIO=1`.
- `go test -race ./...`, `go vet ./...`, `gofmt -l .`, and a cgo build are the
  completion gate.

## Extension points

### Add a format

1. Add the extension to `audio.DefaultAudioExtensions()` (or document use of
   `extra_audio_extensions` for site-specific formats).
2. The main wiring registers every default extension with the FFmpeg decoder, so
   no decoder change is needed if FFmpeg supports it.
3. Add a scanner/registry test and a README entry. Discovery is extension-based;
   the file is not probed just to decide whether to show it.

### Replace or add a decoder backend

Implement `audio.Decoder.Open(ctx, audio.Request) (audio.Stream, error)` and
register it for the relevant extensions. The player only depends on the interface,
so an alternative backend (for example libavcodec or a persistent stream) can be
introduced without changing the queue or TUI. Keep local-path rejection, process/
resource cleanup, and sample format (s16le interleaved at the requested rate/
channels) consistent with the FFmpeg decoder.

### Change persistence

Bump the store schema version and add a read path/migration before changing
`queue.Snapshot` tags, the `active_tab`/`tabs` envelope, or the bookmark
`version`/`paths` envelope. Preserve atomic writes, per-tab pruning, mode `0600`,
restore-pending suppression, bookmark dirty/flush ordering, and exit flushes. Add
round-trip and corrupt-version tests for each file.

### Change CUE behavior

Keep the boundary model (`INDEX 01` → next `INDEX 01` or file end), the
invalid-CUE-never-hides-audio invariant, and scanner validation before hiding.
Add tests for pregap, multi-file, last-track duration, missing FILE, and
encoding/path edge cases.

## Known limitations and follow-ups

- FFmpeg process startup causes short gaps between items; same-file CUE tracks are
  not gapless. A persistent decoder backend is the intended future path.
- Linux-only. malgo/miniaudio requires cgo; there is no headless output backend.
- Metadata cache is in-memory and unbounded per observed file version. Probe
  goroutines are bounded at four running `ffprobe` processes but one waiting
  goroutine per eligible item is still created.
- Transport status for rapid overlapping actions can briefly show an older
  “playing …” message even though the latest item wins; playback ordering itself is
  serialized.
- Shuffle/repeat toggled before a pending startup restore completes may be
  overwritten by the restored snapshot and are not persisted in that window;
  tab switches in that window are also overwritten by the saved active tab.
- A failed startup restore leaves saves suppressed until the first real queue
  mutation, preserving the existing file rather than overwriting it.
- Every queue change rewrites all ten tab snapshots to one JSON file. Large
  queues in many tabs make each save proportionally heavier.
- Some terminal emulators consume `Alt+digit` themselves, so the default tab
  shortcuts may need rebinding.
- Event identity is item-ID-based; replaying the exact same queue item in a narrow
  window can still accept an already-queued finished event.
- M3U path lines with leading whitespace before a URL are treated as local paths
  (and then skipped as missing); there is no network exposure.
- The real malgo device/callback path is only exercised with
  `PLAYER2_TEST_AUDIO=1`; normal CI covers the processor with fakes.
