# Mailbox

A GTK4 desktop mail client for Linux and GNOME. It connects to Gmail through
the Gmail API and to other providers over IMAP, and keeps your mail in a local
database.

![Inbox with AI tags next to an open conversation with one-line AI summaries](screenshots/main.png)

Mailbox can also use an AI model of your choice to tag the inbox, summarize
conversations, draft replies and translate mail. The AI is off until you
configure one.

## Install

Releases contain an x86_64 RPM, built on Fedora 45. Install it with
[grm](https://github.com/jsnjack/grm):

```bash
grm install jsnjack/mailbox --filter rpm
```

Or download the RPM from
[Releases](https://github.com/jsnjack/mailbox/releases/latest) and install it
with dnf:

```bash
sudo dnf install ./mailbox-*.x86_64.rpm
```

To build from source on Fedora:

```bash
sudo dnf install golang gtk4-devel libadwaita-devel webkitgtk6.0-devel libsoup3-devel libsecret-devel
make build
./bin/mailbox
```

The first build compiles the GTK bindings and takes about 10–15 minutes. Later
builds use the cache.

## Connect an account

Open the main menu (☰) → **Add account…** and pick a provider. You can add
several accounts, each with its own name and signature.

| Provider | What you need |
|---|---|
| Yahoo, iCloud, Fastmail, other IMAP servers | An app password from the provider |
| Gmail | Your own Google OAuth client, saved as `~/.config/mailbox/credentials.json` |
| Outlook / Office 365 | Your own Azure app registration, with its client ID in `MAILBOX_MS_CLIENT_ID` |

[docs/SETUP.md](docs/SETUP.md) has the steps for each provider.

## Usage

- **Search:** `/` searches the mail stored on this computer. Switch the scope to
  **All mail on server** to search the rest.
- **Snooze:** right-click a conversation and pick a preset or a date. The AI can
  also suggest a time based on the message, such as an hour before a meeting.
- **Unsubscribe:** use the reader's ⋮ menu for one sender, or **Subscriptions…**
  in the list's ⋮ menu to see every mailing list, sorted by volume.
- **Invites:** a calendar invite shows a card with Accept, Maybe and Decline.
- **Undo send:** a sent message is held for 5 seconds by default. A failed send
  is retried up to five times, then stays in the Outbox until you act on it.

| Key | Action | Key | Action |
|---|---|---|---|
| `j` / `k` | Next / previous conversation | `s` | Star / unstar |
| `r` | Reply all | `u` | Mark unread |
| `f` | Forward | `!` | Report spam / not spam |
| `c` | New message | `t` | Translate |
| `a` or `e` | Archive | `/` | Search |
| `#` | Move to Trash | `?` | Show and change shortcuts |

## AI

Set the provider, endpoint, model and API key in **Preferences → AI**, then
restart Mailbox the first time. It accepts Anthropic and any OpenAI-compatible
endpoint, including a model on your own machine. If you list several models, the
next one takes over when the first fails.

Once configured, every AI feature is on, and Mailbox sends inbox mail from all
accounts to that endpoint to tag it. You can turn off each feature under
**AI Features** in Preferences.

Local models vary widely: the seven we measured scored from 34% to 96% on inbox
tagging, weighted by how often each tag occurs.
[docs/BENCHMARK.md](docs/BENCHMARK.md) has the results and explains how to test
a model on your hardware.

## Files

| What | Where |
|---|---|
| AI configuration | `~/.config/mailbox/config.toml` |
| Preferences, shortcuts, signatures | `~/.config/mailbox/` |
| Mail database | `~/.local/share/mailbox/mailbox.db` |
| Attachment cache | `~/.cache/mailbox/attachments/` |
| Passwords, sign-in tokens, AI keys | System keyring |

[docs/configuration.md](docs/configuration.md) lists every setting and
environment variable. `mailbox --help` lists the command-line options, including
`mailbox sync`, which syncs a Gmail account without opening a window.

## Limitations

- **Offline reading:** a new account starts with its newest 500 messages. Inbox
  mail is downloaded in full, but other messages need a connection the first
  time you open them.
- **Remote images:** they load by default, which can tell the sender you opened
  the message. Known tracking pixels are removed. To block all remote images,
  turn off **Load external images automatically** in Preferences.
- **Gmail sign-in:** Google ends sign-ins after 7 days while your OAuth client
  is in Testing mode. [docs/SETUP.md](docs/SETUP.md#gmail--native-api) explains
  how to avoid this.
- **Outlook:** `MAILBOX_MS_CLIENT_ID` must be set every time Mailbox starts, not
  only when you add the account.
- **Snooze over IMAP:** snoozes stay on this computer. Gmail snoozes are saved
  as labels, so they also work in Mailbox on your other computers.
- **Source builds:** GNOME shows notifications and opens `mailto:` links only
  with the RPM installed, because the RPM provides the desktop entry.

## Development

`make check` formats, vets, builds, tests and lints. `make smoke` runs the GTK
tests on a virtual screen. [AGENTS.md](AGENTS.md) describes the architecture and
links to the design notes in `docs/`.

## License

[MIT](LICENSE)
