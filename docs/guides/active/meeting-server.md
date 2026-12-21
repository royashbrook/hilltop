# Running a meeting place server, and losing one

This guide is for an operator. It deploys nothing. Use loopback addresses and temporary directories to try it.

## Run

```sh
hilltop server run --data /srv/hilltop --listen 127.0.0.1:7460
```

The data directory must be private (0700). It holds one SQLite database, and a folder for the files people send. The first line of output is `{"listening":"http://127.0.0.1:7460"}` (with an `"email"` field when email recovery is set up, and a `"push"` field when push notifications are). Keep the listener on loopback, behind an HTTPS reverse proxy.

## Behind nginx

Use these settings and `--behind-proxy` together:

```sh
hilltop server run --data /srv/hilltop --listen 127.0.0.1:7460 --behind-proxy
```

```nginx
server {
    listen 443 ssl;
    server_name chat.example.com;
    ssl_certificate     /etc/ssl/chat.example.com/fullchain.pem;
    ssl_certificate_key /etc/ssl/chat.example.com/key.pem;

    client_max_body_size 32m;
    location / {
        proxy_pass http://127.0.0.1:7460;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_buffering off;
        proxy_read_timeout 90s;
    }
}
```

- **The flag and the `X-Forwarded-For` line belong together.** Limits against abuse count by address. Without the flag, everyone shares the proxy's address, so one stranger can use up the limits for all. Without the line, callers can claim any address and no limit holds. The server cannot tell either mistake from normal use.
- **`client_max_body_size`** lets apps give back messages after a restore. The nginx default of 1 MB also refuses long messages and every piece of a file.
- **Buffering off** delivers changes as they happen.
- Each open app holds one connection to nginx and one from nginx to the server, so allow for both in `worker_connections` and the open file limit.

After any change to the proxy, check the limits from another machine. Every request below claims a different address, so it should print `not_found` 30 times and then `rate_limited`. Your own address then waits up to ten minutes before it can open a link.

```sh
for i in $(seq 35); do
  curl -s -H "X-Forwarded-For: 203.0.113.$i" -d '{"proof":""}' \
    https://chat.example.com/v1/links/AAAAAAAAAAAAAAAAAAAAAA/look; echo
done
```

Then open a link from a different network. If that is refused too, the flag is missing.

## A server for people you know

Anyone who has a server's address can start a chat or an account on it. Limits against abuse are all that hold a stranger back. To keep a server for your own people, add `--closed`:

```sh
hilltop server run --data /srv/hilltop --listen 127.0.0.1:7460 --behind-proxy --closed --signups 127.0.0.1:7461
```

- **Nobody can create an account through the proxy.** `--signups` opens a second address where accounts can be created. It must be a loopback address, and the server refuses to start with any other. Never proxy it, and leave `--signups` out except while you are adding someone. Without it, no account can be created at all.
- **Only a signed-in device can start a chat.**
- **Joining with a link is unchanged.** Anyone you invite gets in without an account. They can't start chats of their own here.

To add someone, work on the server's own machine with a new private folder for each account, and give every command that same `--profile`:

```sh
set -e
profile=$(mktemp -d)
hilltop --profile "$profile" server use http://127.0.0.1:7461
hilltop --profile "$profile" account create --from-json
hilltop --profile "$profile" --json sign-out
```

Creating an account signs that folder in as the account's first device, and changing the password later doesn't sign it out. So sign it out while the second address is still up, and stop if any command fails. `sign-out` must print `"remote_revoked":true`. If it doesn't, the server hasn't heard yet: keep the folder and run `hilltop --profile "$profile" sync` until it has. Delete the folder only after that.

The person then signs in from their own device at the public address and changes the password. Before they use the account, `hilltop devices` there must list only that device.

## What it holds

The database holds sealed messages, sealed names, hashed credentials, and optional accounts with their active devices, password verifiers, sealed vaults, and short-lived QR pairing and email verification records. It holds no chat keys and no plaintext passwords. Unless a person opts in to email recovery, it holds no plaintext vault keys either; when they verify a recovery email, it stores a recovery copy of their vault key so a 6-digit email code can restore their chats. Whoever has it learns which seats share a chat, which devices and chats belong to an account, any verified recovery emails, sizes and times, and nothing that was said. All account, device, and recovery state lives in the same single `server.db` snapshot. Restores clear all pending email codes and reset tokens along with pairing sessions. They also clear read marks, which devices send again.

## Email recovery (optional)

Password reset by email uses Cloudflare Email Sending. Set these environment variables when running `hilltop server run`:

| Variable | Required | Purpose |
|---|---|---|
| `CLOUDFLARE_ACCOUNT_ID` | Yes (with the other two) | Cloudflare account ID for the Email Sending API. |
| `CLOUDFLARE_EMAIL_API_TOKEN` | Yes (with the other two) | API token with Email Sending permission. Never logged. |
| `CLOUDFLARE_EMAIL_FROM` | Yes (with the other two) | Sender email address on a verified domain. |
| `HILLTOP_EMAIL_FROM_NAME` | No | Sender display name. Defaults to `Hilltop`. |
| `HILLTOP_EMAIL_REPLY_TO` | No | Optional reply-to email address (plain string). |

If none of the three required variables are set, the server starts normally with email recovery disabled (`GET /v1/health` omits `email`, and email endpoints return `503 email_unavailable`). If only some of the three are set, `server run` exits at startup naming the missing variables.

Server logs and error responses never include the API token, verification codes, or recipient addresses.

## Push notifications (optional)

The iPhone app hears of new messages through Apple. Apple takes pushes only from a key that belongs to the app's developer team, so this is for whoever builds the app they serve. **Without a key a server works as it always has.** The app still shows everything while it's open. It's never asked for its push address by a server that has no key.

| Variable | Required | Purpose |
|---|---|---|
| `HILLTOP_APNS_PRODUCTION_KEY` | One of the two keys | Path to the `.p8` key file for TestFlight and App Store builds. |
| `HILLTOP_APNS_SANDBOX_KEY` | One of the two keys | Path to the `.p8` key file for builds run from Xcode. May be the same file if the key covers both. |
| `HILLTOP_APNS_PRODUCTION_KEY_ID`, `HILLTOP_APNS_SANDBOX_KEY_ID` | No | The key's ID. Read from the file name when it's still `AuthKey_<KEYID>.p8`. |
| `HILLTOP_APPLE_TEAM_ID` | With a key | The Apple team the keys belong to. |
| `HILLTOP_APNS_TOPIC` | No | The app's bundle ID. Defaults to `com.opentangle.Hilltop`. |

Keep the key file readable only by the account that runs the server. If only part of this is set, or a key can't be read, `server run` exits at startup and says which variable is wrong, without repeating its value. Otherwise the first line of output says what can be sent:

```json
{"listening":"http://127.0.0.1:7460","push":"apns, production (key ABC123DEFG)"}
```

To see what Apple says about one phone, use the same environment:

```sh
hilltop server push-test --token HEX --env production --data /srv/hilltop
```

It prints `{"outcome":"sent","status":200,"apns_id":"…","environment":"production"}`, and exits 1 with Apple's `reason` for anything else. If Apple says the address is `dead` and `--data` is given, the address is deleted. `--background` sends the kind that asks a phone what was read on another device.

A push says "New message" and carries a random tag that only the phone can match to a chat. Apple learns that a phone got a message and when. The server learns which seats have a phone, its push address, and until when a chat is snoozed. Addresses are in the database and its snapshots, and never in the logs. They go when the phone is signed out or removed, when its seat ends, or when Apple calls them dead.

Pushes never hold up messages. Messages less than 1.5 seconds apart make one push, a failed one is tried once more, and if Apple is out of reach for long, new ones are dropped.

## Files

Files people send are kept sealed in `files` inside the data directory, for 30 days or until their chat ends. They may take up 5 GB in all. `--files-space 20GB` changes that, and `--files-space 0` takes none.

When the room is used up or the disk reserve runs low, the oldest finished files are removed first to make room (unfinished uploads are left alone). If a new file still can't fit without crossing the 2 GB disk reserve or a limit, it's refused and the sender is told there's no room right now. Messages carry on. The smallest file counts as 64 KB.

The server can't read files, so it can't look for anything in them. If someone reports a chat, this deletes every file in it and leaves the chat itself alone:

```sh
hilltop server delete-files CHAT --data /srv/hilltop
```

CHAT is the 32-character ID that `hilltop chats --json` shows to anyone in the chat. It says how many files it deleted. The server may be running.

## Back up

```sh
ssh server 'hilltop server snapshot --data /srv/hilltop' > snapshot.db
hilltop server check snapshot.db
```

`snapshot` writes a consistent copy to standard output while the server keeps running. `check` proves the file is a whole Hilltop database and prints one line of JSON:

```json
{"ok":true,"epoch":"…","chats":12,"seats":40,"entries":3180,"links":9,"bytes":1048576,"newest_entry_at":1797622928740,"sha256":"…"}
```

It exits 1 with `"ok":false` and a `problem` otherwise. Count a backup only after `check` passes on the backup machine. `newest_entry_at` shows how fresh it is. A snapshot holds only what the server holds, so encrypt it for the metadata's sake and keep it off the server. It leaves out files people sent.

[Back up a meeting place server](server-backups.md) does this every hour, with encryption, thinning and alarms.

## Restore

On a fresh machine, into an empty directory:

```sh
hilltop server restore --data /srv/hilltop < snapshot.db
hilltop server run --data /srv/hilltop --listen 127.0.0.1:7460
```

`restore` refuses a directory that already has a database. It prints the same report as `check`.

## What a restore does to people

A snapshot is older than what people have seen, so a restore goes back in time. The server and the apps repair that between them. Nobody is asked to do anything unless noted here.

- **Every link the snapshot knew is closed, and later ones never existed.** Any of them may have been used or revoked since. Someone holding an unused invitation needs a new one.
- **Messages come back.** Each app gives the server what it holds from after the snapshot, before it sends anything new. The server keeps each message once. People who had read them do not see them as unread again.
- **Leavings and removals come back the same way,** carried by any app that saw them and proved by the signature of whoever left or did the removing.
- **Someone who joined after the snapshot has lost their seat.** Their app keeps their copy of the chat, tells them the server was restored from an earlier backup and asks them to get a new link. When they rejoin they keep their history and their earlier messages are still theirs.
- **A chat started after the snapshot** is started again by the app of whoever started it, with its messages. Its other members need new links.

Know these limits:

- Until the first app that saw a removal reconnects, the restored server does not know about it, and a removed seat that kept its credential could read and post in that chat. The removal is replayed before any later message, so nothing said after the removal is exposed. Anyone the removed person let in meanwhile goes with them. This window is the price of hourly snapshots. Shorter intervals shrink the chance, and continuous replication of the database would close it.
- A member who left after the snapshot and whose app never runs again is shown as a member until another app that saw them leave reconnects.
- Messages that no surviving app holds are gone.
- Files are not in the snapshot. Whoever opened one still has it. Anyone else is told to ask the sender for it again.

[Rehearse a restore](server-backups.md#rehearse) before relying on it.
