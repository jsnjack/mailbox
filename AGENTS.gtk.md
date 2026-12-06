# GTK Application Conventions

Applies to Go GTK4 and libadwaita desktop apps in addition to
`AGENTS.universal.md` and `AGENTS.go.md`.

## Threads and packages

- Only `internal/ui` and packages that exist to serve it, such as a cgo
  bridge or a WebKit view, import gotk4. Every other package builds and
  tests without GTK.
- A goroutine never touches a widget. It does its work, then passes only the
  widget update to `dispatch.Main(fn)`, a one-line wrapper around
  `glib.IdleAdd` in `internal/dispatch`. Call `glib.IdleAdd` directly only on
  the main thread, to defer work until a signal handler returns.
- File, network, process and database work never runs on the GTK thread.

## Status and AI

- Show background work in one status surface: the active operation with a
  spinner, optional progress, its finished or failed state, and the model
  that answered when AI is involved. Use the window's persistent bottom panel
  if it has one; otherwise float a card in a `GtkOverlay`. The surface keeps
  a fixed height, so nothing reflows when operations start or end.
- Workers publish to a GTK-free `internal/activity` hub that never blocks
  them, and the UI renders its events. Labels are gerunds while running
  ("Checking grammar") and turn past tense when done ("Checked grammar").
- Preferences configure AI as a priority-ordered list of models, each with a
  provider, model name, endpoint, key and a Test action. Users can add,
  remove and reorder models.
- Failover follows that order. A model that fails is skipped for one minute,
  unless every model is cooling down. Move to the next model only before any
  content reaches the user; after that, show the error. A reply that fails
  validation is retried once on the same model with the error attached, then
  goes to the next model; it does not start the cooldown.
- The environment overrides are `<APP>_AI_PROVIDER`, `<APP>_AI_ENDPOINT`,
  `<APP>_AI_MODEL` and `<APP>_AI_KEY`. `<APP>_AI_MODEL` replaces the list
  with that one model.
- AI output is a preview. It changes the document, the data or the remote
  service only when the user applies it.

## Settings and secrets

- Preferences write only the fields that changed, and keep the fields,
  comments and keys they do not show.
- Store secrets with `github.com/zalando/go-keyring`. AI keys use the service
  `<app>-ai`, one entry per endpoint URL; other secrets use `<app>`, or
  `<app>-<purpose>` when there are several kinds. When the keyring fails,
  show the error in the UI; never fall back to the config file.

## Interaction

- Every operation is an action (`win.<name>`, or `app.<name>` when it is
  app-wide) registered from one table that holds its accelerator and label.
  The shortcuts dialog is built from the same table. `Ctrl+,` opens
  Preferences and `Ctrl+?` the shortcuts.
- An action that can be reversed runs at once and shows a toast with Undo.
  Ask for confirmation only before something that cannot be undone.
- GTK CSS uses Adwaita's named colours (`@accent_color`, `@error_color`,
  `@warning_color`, `@success_color`), so the accent and dark style apply.
  A WebKit page, which cannot read them, uses Adwaita's palette values with a
  dark variant. Colour marks state and never carries meaning alone.

## Tests and running

- GUI tests skip unless `<APP>_UI_SMOKE=1`, so `go test ./...` never needs a
  display. `make smoke` runs them through `scripts/headless-gui.sh`; run it
  after every UI change. A test that builds an application gives it its own
  ID and `gio.ApplicationNonUnique`.
- The app reads `<APP>_APP_ID` to override its application ID. A run that
  needs the keyring uses `HEADLESS_DESKTOP_BUS=1 scripts/headless-gui.sh`
  with `<APP>_APP_ID` set and temporary XDG directories, because on the
  desktop's bus a second instance hands its command line to the user's app.
- `make run` starts the app on the user's desktop and is for the user only.
  To check a change, run `make smoke` or a command through the wrapper.
- Under `--trace`, give the log handler a duplicate of fd 2 (`syscall.Dup`)
  as its stderr, then point fd 2 at the trace file (`syscall.Dup2`). GLib
  warnings and Go panics then go to the log instead of the terminal, the one
  change `--trace` makes to stderr; `--debug` output still reaches the
  terminal, and no line is written twice.

## Packaging

- A new app's application ID is `com.jsnjack.<app>`. Changing an existing
  app's ID breaks its desktop file and settings, so flag it first. `data/` holds
  `<id>.desktop`, the icon in `data/icons/hicolor/scalable/apps/`, and
  `<id>.metainfo.xml.in`, from which `make` generates the metainfo with the
  monova version. The RPM spec lives in `packaging/`.
- `make release` publishes an RPM and a tarball for Linux amd64 only. This
  replaces the static-build rule in `AGENTS.go.md`: GTK needs cgo, so the
  Makefile exports `CGO_ENABLED=1`, has no cross-compiled or macOS targets,
  and builds without `-trimpath`, which, like a CGO flag, changes the cache
  key of every gotk4 package.

## gotk4 traps

- Text buffer positions count characters, but Go strings index bytes.
  Convert a byte offset `i` into `s` with `utf8.RuneCountInString(s[:i])`.
- `SetObjectProperty` with a `*gdk.RGBA` panics. Pass the colour as a string.
- A handler that receives a `GdkEvent`, as `EventControllerLegacy` does, logs
  GLib assertions on every event. Use a gesture or controller whose signals
  carry plain values.
- A timer callback that returns false removes its source. Clear the stored
  source ID inside that callback, because `glib.SourceRemove` on a removed
  source logs a GLib critical.
- A scrolled window has no natural height. Give an `adw.Dialog` an explicit
  content height. An `adw.AlertDialog` follows its content, so set the
  scroller's minimum and maximum content height instead.
- A widget can be missing from the pinned bindings or from the installed
  libadwaita. Check the binding's package directory and
  `nm -D /usr/lib64/libadwaita-1.so.0` before using a new one.

## GTK binding set

Pin the shared **GTK binding set** so the slow cgo build of gotk4 runs once
and every GTK app reuses it from `GOCACHE`:

| Module | Version |
|--------|---------|
| `github.com/diamondburned/gotk4/pkg` | `v0.4.2-0.20261031093702-169e0f82bca8` |
| `github.com/diamondburned/gotk4-adwaita/pkg` | `v0.0.0-20261031204147-41c057c79b39` |
| `github.com/diamondburned/gotk4-webkitgtk/pkg` | `v0.0.0-20261109000950-66cf86a3cbde` |
| `golang.org/x/sync` | `v0.25.0` |

Pin `golang.org/x/sync` even when the app itself does not use it: gotk4
imports it, so a different version changes the cache key of every gotk4
package. After `go get -u`, check that the set has not moved. Change the set
here and in all GTK apps together, and add no app-specific CGO flags. In a
correctly aligned app, `go list -export -f '{{.Export}}'
github.com/diamondburned/gotk4/pkg/gtk/v4` prints the same cache file as in
every other GTK app.
