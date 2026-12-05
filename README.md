<p align="center">
  <img src="assets/oto.svg" width="256" height="256" alt="oto">
</p>

<p align="center">
  <a href="https://github.com/catgirl-systems/oto/releases/latest"><img src="https://img.shields.io/github/v/release/catgirl-systems/oto" alt="Latest release"></a>
  <a href="https://github.com/catgirl-systems/oto/actions/workflows/release.yml"><img src="https://github.com/catgirl-systems/oto/actions/workflows/release.yml/badge.svg" alt="Release CI"></a>
  <a href="https://github.com/catgirl-systems/oto/releases/tag/v0.7.7"><img src="https://img.shields.io/badge/coverage%20v0.7.7-77.0%25-green" alt="Statement coverage: 77.0% at v0.7.7"></a>
  <a href="https://github.com/catgirl-systems/oto/pkgs/container/oto"><img src="https://img.shields.io/badge/GHCR-oto-blue?logo=docker" alt="Container image"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-AGPL--3.0--only-blue" alt="License: AGPL-3.0-only"></a>
</p>

**Soulseek in your terminal.** Search, share and transfer files on Linux. No slskd required.

![Connected oto terminal searching two peers, downloading a folder from each, pausing and resuming transfers, chatting in a room, and showing transfer statistics](assets/demo.gif)

Search with `/`, browse a result with `b`, select a file with `Space`, and download with `d`. In Transfers, `p` pauses and `r` resumes. In Community, `]` switches to Rooms, `J` joins a room and `i` writes a message.

[Without Docker](#without-docker) · [With Docker](#with-docker) · [Basics](#basics) · [Nicotine+ comparison](#nicotine-comparison)

## Without Docker

Download the [latest binary](https://github.com/catgirl-systems/oto/releases/latest) for your architecture, rename it to `oto`, then:

```sh
chmod +x oto
./oto
```

First launch asks for your Soulseek credentials, download directory and shares. Install **ffmpeg** if you want audio metadata; it is optional.

To build instead, with Go 1.26.10+:

```sh
git clone https://github.com/catgirl-systems/oto.git
cd oto
go build -o oto ./cmd/oto
./oto
```

For an always-on session, run `./oto daemon` under systemd or in tmux after setup. Start `./oto` in another terminal to attach; quitting an attached UI leaves that daemon running. Otherwise, the UI starts its own daemon and stops it on exit.

## With Docker

Save as `compose.yaml`. Change the credentials, set `PUID`/`PGID` to your `id -u`/`id -g`, and point `./music` at the folder you want to share.

```yaml
services:
  oto:
    image: ghcr.io/catgirl-systems/oto:latest
    environment:
      PUID: "1000"
      PGID: "1000"
      OTO_USERNAME: your-soulseek-username
      OTO_PASSWORD: your-soulseek-password
    volumes:
      - ./oto-config:/config
      - ./downloads:/downloads
      - ./music:/shares/music:ro
    ports:
      - "50300:50300/tcp"
    restart: unless-stopped
    logging:
      driver: json-file
      options:
        max-size: "10m"
        max-file: "3"
        compress: "true"
```

```sh
chmod 600 compose.yaml
mkdir -p oto-config downloads music
docker compose up -d
docker compose exec --user abc oto oto --config /config/config.json
```

The last command opens the TUI; quitting it leaves transfers running. The image includes ffmpeg and supports amd64/arm64. Pin `:0.7.7` instead of `:latest` to avoid automatic version changes when pulling.

Configuration is created at `./oto-config/config.json`; state also lives under `./oto-config`. The default share is `/shares/music`. Edit settings in the TUI, or stop the container before editing the file and start it again afterward. Environment values override the file. Treat the Compose file as a secret; don't commit it.

## Basics

| Key | Action |
| --- | --- |
| `Tab` / `Shift+Tab` | Switch workspaces |
| `/` | Search or add an item |
| `f` | Filter results / find in a browse list |
| `Space` | Select files |
| `d` | Download; cancel in Transfers |
| `D` in Search / Browse | Download the highlighted file with a different local filename |
| `p` / `r` in Downloads | Pause / resume |
| `s` in Settings | Save changes |
| `?` | Full keyboard guide |
| `q` | Quit |

Headless controls, with a daemon running:

```sh
./oto status
./oto transfers
./oto pause DOWNLOAD_ID
./oto resume DOWNLOAD_ID
./oto rescan
```

- **Configuration:** `~/.config/oto/config.json`; **state:** `~/.local/state/oto/` (XDG overrides supported). See [config.example.json](config.example.json) for settings; its paths are Docker defaults.
- **Download status:** after 30 seconds without file data while a network read is pending, rows show `Waiting · 42s`; select the file for `Waiting for peer data · 42s`. This describes an observation, not the cause of the stall; setup and local writes are not labelled as peer waits. Retrying downloads show `Retry in 1:05` (minutes:seconds), retaining the observed failure reason in the selected-file detail. `Retry pending` means the existing retry deadline has passed, not that a new attempt has started. Both indicators refresh through normal polling, use daemon time, and leave retry scheduling unchanged. Older daemons without this metadata retain their basic status labels.
- **Download as:** highlight one file in Search or Browse and press `D`. Edit its local filename (including the extension), then Enter to queue or Esc to cancel. The normal per-user directory and remote filename stay unchanged; restart/resume, filters and collision handling still use the existing download flow. Clear other selections first; folders, batches and active downloads cannot be renamed. Paged Browse keeps snapshot revision checks and requires an updated daemon; an older daemon rejects the action rather than silently downloading with the original name.
- **Large shares:** Settings → Browse controls maximum files/folders (default 2,000,000), compressed response size (64 MiB), and decompressed response size (256 MiB). Saved changes apply to the next browse without reconnecting. These are payload limits, not total RAM limits: decoded snapshots use additional memory. JSON keys live under `browse` in the example config; accepted ranges are 1–10,000,000 entries, 1–256 MiB compressed, and 1–1024 MiB decompressed.
- **Browse memory:** the daemon streams decompression and retains directory-grouped snapshots. The TUI loads folders on expansion, with at most 200 entries per page; Previous/Next replaces that folder's page instead of accumulating its files. Local browse replies have a 2 MiB cap. Navigation and `f` search use the existing snapshot, not another peer request. Selection includes unloaded descendants, and `s` saves the full snapshot (temporarily expanding paths for the cache writer).
- **Connectivity:** allow incoming TCP **50300** for best results. NAT-PMP/UPnP forwarding is attempted automatically. VPN users can select a network interface in Settings.
- **Accounts:** Soulseek allows one session per username—don't run oto and another client on the same account simultaneously.
- **Privacy:** Soulseek traffic is not encrypted. Only share files you intend to make public.
- **Backups:** stop oto before copying its state directory, including SQLite sidecars. Unsupported database schemas are rejected, not migrated.

[AGPL-3.0-only](LICENSE). Offline country data: [ip-location-db](https://github.com/sapics/ip-location-db), PDDL.

## Nicotine+ comparison

oto focuses on file sharing and a detachable terminal UI. [Nicotine+](https://nicotine-plus.org/) also has a desktop GUI, chat, buddies, user profiles and plugins.

<details>
<summary>Full feature comparison</summary>

:white_check_mark: supported · :x: unavailable · :fast_forward: different approach

### Network and session (25/25 - 100%)

| Feature | oto | Nicotine+ |
| --- | --- | --- |
| Soulseek account login | :white_check_mark: | :white_check_mark: |
| Create a new account by logging in with unused credentials | :white_check_mark: | :white_check_mark: |
| Custom Soulseek server | :white_check_mark: | :white_check_mark: |
| Configurable listening address and port | :white_check_mark: | :white_check_mark: |
| Incoming direct peer connections | :white_check_mark: | :white_check_mark: |
| Direct outbound peer connections | :white_check_mark: | :white_check_mark: |
| Server-mediated firewall piercing | :white_check_mark: | :white_check_mark: |
| Distributed-search network participation | :white_check_mark: | :white_check_mark: |
| Respond to incoming searches | :white_check_mark: | :white_check_mark: |
| Automatic reconnect after connection failure | :white_check_mark: | :white_check_mark: |
| Manually connect and disconnect without quitting | :white_check_mark: | :white_check_mark: |
| Configure whether to connect on startup | :white_check_mark: | :white_check_mark: |
| Bind Soulseek traffic to a VPN or network interface | :white_check_mark: | :white_check_mark: |
| Automatic UPnP port forwarding | :white_check_mark: | :white_check_mark: |
| Automatic NAT-PMP port forwarding | :white_check_mark: | :white_check_mark: |
| External listening-port check | :white_check_mark: | :white_check_mark: |
| Public IP address lookup | :white_check_mark: | :white_check_mark: |
| Limit the server connection MTU | :white_check_mark: | :x: |
| Show server announcements | :white_check_mark: | :white_check_mark: |
| Change Soulseek password from the client | :white_check_mark: | :white_check_mark: |
| Online, away, and offline status controls | :white_check_mark: | :white_check_mark: |
| Automatic away status after inactivity | :white_check_mark: | :white_check_mark: |
| Automatic private-message reply while away | :white_check_mark: | :white_check_mark: |
| Check remaining Soulseek supporter privileges | :white_check_mark: | :white_check_mark: |
| Gift Soulseek privileges to another user | :white_check_mark: | :white_check_mark: |

### Search (32/32 - 100%)

| Feature | oto | Nicotine+ |
| --- | --- | --- |
| Global file search | :white_check_mark: | :white_check_mark: |
| Exact quoted phrases | :white_check_mark: | :white_check_mark: |
| Excluded search terms | :white_check_mark: | :white_check_mark: |
| Partial-word search terms | :white_check_mark: | :white_check_mark: |
| Search files in joined rooms | :white_check_mark: | :white_check_mark: |
| Search files shared by all buddies | :white_check_mark: | :white_check_mark: |
| Search files shared by specific users | :white_check_mark: | :white_check_mark: |
| Cache results and refilter without another network search | :white_check_mark: | :white_check_mark: |
| Include-text result filter | :white_check_mark: | :white_check_mark: |
| Exclude-text result filter | :white_check_mark: | :white_check_mark: |
| Regular-expression result filters | :white_check_mark: | :x: |
| File-extension result filter | :white_check_mark: | :white_check_mark: |
| Generic audio, video, image, document, archive, and executable filters | :white_check_mark: | :white_check_mark: |
| File-size comparisons and ranges | :white_check_mark: | :white_check_mark: |
| Bitrate comparisons and ranges | :white_check_mark: | :white_check_mark: |
| Duration comparisons and ranges | :white_check_mark: | :white_check_mark: |
| Available-upload-slot filter | :white_check_mark: | :white_check_mark: |
| Public/private-file filter | :white_check_mark: | :white_check_mark: |
| Display locked private search results | :white_check_mark: | :white_check_mark: |
| Country-code result filter | :white_check_mark: | :white_check_mark: |
| Persistent search history | :white_check_mark: | :white_check_mark: |
| Persistent filter history | :white_check_mark: | :white_check_mark: |
| Configurable default result filters | :white_check_mark: | :white_check_mark: |
| Persistent wishlist searches | :white_check_mark: | :white_check_mark: |
| Periodically rerun wishlist searches | :white_check_mark: | :white_check_mark: |
| Store filters per wishlist item | :white_check_mark: | :white_check_mark: |
| Manually rerun a wishlist item | :white_check_mark: | :white_check_mark: |
| Notify when a wishlist finds results | :white_check_mark: | :white_check_mark: |
| Disable responses to incoming searches | :white_check_mark: | :white_check_mark: |
| Configure minimum incoming search length | :white_check_mark: | :white_check_mark: |
| Configure maximum results returned to peers | :white_check_mark: | :white_check_mark: |
| Honor server-provided excluded search phrases | :white_check_mark: | :white_check_mark: |

### Browsing users and files (14/14 - 100%)

| Feature | oto | Nicotine+ |
| --- | --- | --- |
| Browse another user's shares | :white_check_mark: | :white_check_mark: |
| Browse your own shares | :white_check_mark: | :white_check_mark: |
| Refresh a user's share list | :white_check_mark: | :white_check_mark: |
| Jump from a search result to its user's folder | :white_check_mark: | :white_check_mark: |
| Browse public and private entries returned by a peer | :white_check_mark: | :white_check_mark: |
| Search within a loaded share list | :white_check_mark: | :white_check_mark: |
| Download selected files | :white_check_mark: | :white_check_mark: |
| Download a loaded folder subtree | :white_check_mark: | :white_check_mark: |
| Request and download a complete remote folder recursively | :white_check_mark: | :white_check_mark: |
| Choose a different download destination interactively | :white_check_mark: | :white_check_mark: |
| Save a remote share list to disk | :white_check_mark: | :white_check_mark: |
| Reopen a saved share list, including while offline | :white_check_mark: | :white_check_mark: |
| Show progress while retrieving large share lists | :white_check_mark: | :white_check_mark: |
| View detailed file properties and media metadata | :white_check_mark: | :white_check_mark: |

### Downloads (31/31 - 100%)

| Feature | oto | Nicotine+ |
| --- | --- | --- |
| Queue individual file downloads | :white_check_mark: | :white_check_mark: |
| Queue multiple selected downloads | :white_check_mark: | :white_check_mark: |
| Resume partial downloads by byte offset | :white_check_mark: | :white_check_mark: |
| Persist downloads across restarts | :white_check_mark: | :white_check_mark: |
| Retry failed downloads | :white_check_mark: | :white_check_mark: |
| Cancel downloads | :white_check_mark: | :white_check_mark: |
| Clear inactive downloads | :white_check_mark: | :white_check_mark: |
| Explicit pause and resume controls | :white_check_mark: | :white_check_mark: |
| Automatically retry transient download failures | :white_check_mark: | :white_check_mark: |
| Configurable maximum concurrent downloads | :white_check_mark: | :x: |
| Keep incomplete files separate from completed downloads | :white_check_mark: | :white_check_mark: |
| Store downloads in per-user subfolders | :white_check_mark: | :white_check_mark: |
| Avoid overwriting collisions by choosing an unused filename | :white_check_mark: | :white_check_mark: |
| Separate folder for files manually sent by other users | :white_check_mark: | :white_check_mark: |
| Rename a file before downloading | :white_check_mark: | :x: |
| Rename a destination folder before downloading | :white_check_mark: | :white_check_mark: |
| Automatic filename-based download filters | :white_check_mark: | :white_check_mark: |
| Force a filtered download to bypass filters | :white_check_mark: | :white_check_mark: |
| Global download speed limit | :white_check_mark: | :white_check_mark: |
| Alternate download speed-limit preset | :fast_forward: | :white_check_mark: |
| Run a command after a file finishes | :white_check_mark: | :white_check_mark: |
| Run a command after a folder finishes | :white_check_mark: | :white_check_mark: |
| Notify when a file or folder finishes | :white_check_mark: | :white_check_mark: |
| Automatically clear finished downloads | :white_check_mark: | :white_check_mark: |
| Automatically clear filtered downloads | :white_check_mark: | :white_check_mark: |
| Allow selected users to send unsolicited files | :white_check_mark: | :white_check_mark: |
| Request and track remote queue position | :white_check_mark: | :white_check_mark: |
| Show transfer speed and progress | :white_check_mark: | :white_check_mark: |
| Estimate elapsed and remaining transfer time | :white_check_mark: | :white_check_mark: |
| Search the network for a transfer's file or folder name | :white_check_mark: | :white_check_mark: |
| Remove the associated incomplete file when deleting a transfer | :white_check_mark: | :white_check_mark: |

### Uploads (30/30 - 100%)

| Feature | oto | Nicotine+ |
| --- | --- | --- |
| Serve shared files to peers | :white_check_mark: | :white_check_mark: |
| Queue competing upload requests | :white_check_mark: | :white_check_mark: |
| Configurable fixed upload-slot count | :white_check_mark: | :white_check_mark: |
| Report upload queue positions | :white_check_mark: | :white_check_mark: |
| Persist completed upload history across restarts | :white_check_mark: | :white_check_mark: |
| Automatically recover unfinished uploads after restart | :white_check_mark: | :x: |
| Retry failed uploads | :white_check_mark: | :white_check_mark: |
| Abort selected uploads | :white_check_mark: | :white_check_mark: |
| Abort every upload from selected users | :white_check_mark: | :white_check_mark: |
| Clear uploads by status | :white_check_mark: | :white_check_mark: |
| Automatically clear finished uploads | :white_check_mark: | :white_check_mark: |
| Automatically clear cancelled uploads | :white_check_mark: | :white_check_mark: |
| Manually send a file to another user | :white_check_mark: | :white_check_mark: |
| Manually send a folder to another user | :white_check_mark: | :white_check_mark: |
| Global upload speed limit | :white_check_mark: | :white_check_mark: |
| Named combined upload/download bandwidth profiles | :white_check_mark: | :x: |
| Alternate upload speed-limit preset | :fast_forward: | :white_check_mark: |
| Limit upload speed per transfer or across all transfers | :white_check_mark: | :white_check_mark: |
| FIFO upload scheduling | :white_check_mark: | :white_check_mark: |
| Round-robin upload scheduling | :white_check_mark: | :white_check_mark: |
| Random upload scheduling | :white_check_mark: | :x: |
| Smallest-file-first upload scheduling | :white_check_mark: | :x: |
| Allocate upload slots until a bandwidth threshold is reached | :white_check_mark: | :white_check_mark: |
| Prioritize buddies in the upload queue | :white_check_mark: | :white_check_mark: |
| Prioritize Soulseek privileged users | :white_check_mark: | :white_check_mark: |
| Per-user queued-file limit (oto includes active files) | :white_check_mark: | :white_check_mark: |
| Per-user queued-byte limit (oto includes active files) | :white_check_mark: | :white_check_mark: |
| Exempt buddies from upload queue limits | :white_check_mark: | :white_check_mark: |
| Wait for active uploads to finish before quitting | :white_check_mark: | :white_check_mark: |
| Message all users currently downloading | :white_check_mark: | :white_check_mark: |

### Shares and permissions (18/19 - 95%)

| Feature | oto | Nicotine+ |
| --- | --- | --- |
| Multiple public share roots | :white_check_mark: | :white_check_mark: |
| Custom virtual names for share roots | :white_check_mark: | :white_check_mark: |
| Add and remove shares without restarting | :white_check_mark: | :white_check_mark: |
| Manual share rescan | :white_check_mark: | :white_check_mark: |
| Scan shares on startup | :white_check_mark: | :white_check_mark: |
| Exclude hidden files and folders | :white_check_mark: | :white_check_mark: |
| Configurable share exclusion patterns | :white_check_mark: | :white_check_mark: |
| Persistent on-disk share index | :white_check_mark: | :white_check_mark: |
| Scheduled daily share rescans | :fast_forward: | :white_check_mark: |
| Force a full share rebuild | :x: | :white_check_mark: |
| Stop an in-progress share scan | :white_check_mark: | :white_check_mark: |
| Report share-scan progress | :white_check_mark: | :white_check_mark: |
| Extract audio metadata while indexing local shares | :white_check_mark: | :white_check_mark: |
| Publish shared folder and file counts | :white_check_mark: | :white_check_mark: |
| Public shares | :white_check_mark: | :white_check_mark: |
| Buddy-only shares | :white_check_mark: | :white_check_mark: |
| Trusted-buddy-only shares | :white_check_mark: | :white_check_mark: |
| Reveal restricted share tiers selectively | :white_check_mark: | :white_check_mark: |
| Use buddy trust as a share permission | :white_check_mark: | :white_check_mark: |

:fast_forward: oto watches share filesystem changes and reconciles after its quiet/max delays instead of waiting for a daily schedule.

### Users, chat, and community (38/39 - 97%)

| Feature | oto | Nicotine+ |
| --- | --- | --- |
| Private messages | :white_check_mark: | :white_check_mark: |
| Queued and offline private messages | :white_check_mark: | :white_check_mark: |
| Persistent private-message history | :white_check_mark: | :white_check_mark: |
| Broadcast a private message to buddies or downloading users | :white_check_mark: | :white_check_mark: |
| Join public chat rooms | :white_check_mark: | :white_check_mark: |
| Browse the room directory | :white_check_mark: | :white_check_mark: |
| Public feed of room messages | :white_check_mark: | :white_check_mark: |
| Create chat rooms | :white_check_mark: | :white_check_mark: |
| Remember and rejoin rooms | :white_check_mark: | :white_check_mark: |
| Create and join private rooms | :white_check_mark: | :white_check_mark: |
| Private-room invitations | :white_check_mark: | :white_check_mark: |
| Private-room member, operator, and owner management | :white_check_mark: | :white_check_mark: |
| Persistent room-wall messages | :white_check_mark: | :white_check_mark: |
| Buddy list | :white_check_mark: | :white_check_mark: |
| Buddy notes | :white_check_mark: | :white_check_mark: |
| Buddy online-status notifications | :white_check_mark: | :white_check_mark: |
| Buddy last-seen timestamps | :white_check_mark: | :white_check_mark: |
| Prioritized buddies | :white_check_mark: | :white_check_mark: |
| Trusted buddies | :white_check_mark: | :white_check_mark: |
| Personal likes and dislikes | :white_check_mark: | :white_check_mark: |
| Interest-based recommendations | :white_check_mark: | :white_check_mark: |
| Similar-user discovery | :white_check_mark: | :white_check_mark: |
| View user profiles | :white_check_mark: | :white_check_mark: |
| Publish a self-description | :white_check_mark: | :white_check_mark: |
| View user country, interests, shares, speed, slots, and queue statistics | :white_check_mark: | :white_check_mark: |
| Resolve and display a user's IP address | :white_check_mark: | :white_check_mark: |
| Ignore users by username | :white_check_mark: | :white_check_mark: |
| Ignore users by IP address | :white_check_mark: | :white_check_mark: |
| Ban users by username | :white_check_mark: | :white_check_mark: |
| Ban users by IP address | :white_check_mark: | :white_check_mark: |
| Ban users by country | :white_check_mark: | :white_check_mark: |
| Custom ban and country-block messages | :white_check_mark: | :white_check_mark: |
| CTCP/client-information requests | :white_check_mark: | :white_check_mark: |
| Keyword and mention detection | :white_check_mark: | :white_check_mark: |
| Chat tab completion | :white_check_mark: | :white_check_mark: |
| Chat spelling checks | :x: | :white_check_mark: |
| Outgoing text substitutions | :white_check_mark: | :white_check_mark: |
| Incoming text censorship patterns | :white_check_mark: | :white_check_mark: |
| `/me` actions and extensible chat commands | :white_check_mark: | :white_check_mark: |

### Extensibility, persistence, and operation (12/17 - 71%)

| Feature | oto | Nicotine+ |
| --- | --- | --- |
| Run the Soulseek client headlessly | :white_check_mark: | :white_check_mark: |
| Interactive command console in headless mode | :white_check_mark: | :white_check_mark: |
| Scriptable transfer and rescan commands through a daemon socket | :white_check_mark: | :x: |
| Run the network session as a standalone background service | :white_check_mark: | :x: |
| Detach and later attach a frontend to the same live session | :white_check_mark: | :x: |
| Keep transfers running after the attached frontend exits | :white_check_mark: | :x: |
| Plugin system | :x: | :white_check_mark: |
| Install, enable, disable, reload, and configure plugins | :x: | :white_check_mark: |
| Plugin hooks for chat, search, users, and transfers | :x: | :white_check_mark: |
| Extensible chat and headless commands | :white_check_mark: | :white_check_mark: |
| Built-in spam, anti-shout, leech-detection, and automation plugins | :x: | :white_check_mark: |
| Persistent chat-room logs | :white_check_mark: | :white_check_mark: |
| Persistent private-chat logs | :white_check_mark: | :white_check_mark: |
| Persistent transfer logs | :white_check_mark: | :white_check_mark: |
| Configurable diagnostic/debug logs | :white_check_mark: | :white_check_mark: |
| Current-session and lifetime transfer statistics | :white_check_mark: | :white_check_mark: |
| Now-playing messages from MPRIS, Last.fm, Libre.fm, or ListenBrainz | :x: | :white_check_mark: |

</details>
