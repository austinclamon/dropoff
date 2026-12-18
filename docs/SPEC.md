# Dropoff spec

How Dropoff works and the decisions behind it. The README covers setup and settings. This file is for anyone changing the code: if a change goes against something here, update this file too.

## Principles

- Easy to run: one program and one Docker image. No database, no accounts, no admin panel.
- All settings are environment variables. A bad setting stops Dropoff at startup with a clear message.
- The data folder is the source of truth. Uploads are plain folders with the original file names.
- No encryption, so pages never say "secure" or "encrypted".
- Downloads are normal file downloads, so phones handle them and can resume them.
- As few outside libraries as possible. Use the latest Go and base images.

## Pages

- `/`: the upload page. It goes from choosing files, to uploading, to the link, without reloading.
- `/d/{id}`: the download page. Single files, folders as zips, everything as one zip, and a QR code.
- `/d/{id}/report`: the report form.
- `/d/{id}/delete` and `/d/{id}/keep`: team pages, opened from email links that carry a secret key. Opening one only asks to confirm. The action happens when the button is clicked, because email scanners open every link.
- `/api/…`: the upload API the upload page uses.
- A missing, expired, or used-up link always shows the same "no longer available" page, so it doesn't reveal which.

## Uploading

1. The page shows the password field when `UPLOAD_PASSWORD` is set, and Turnstile when it's on. A `#key=` link fills in the password and is then removed from the address bar. The part after `#` never reaches the server.
2. People add files or folders by dragging them in or with "Choose files" / "Choose folder". Folder structure is kept. Empty folders and system files (`.DS_Store`, `Thumbs.db`, `desktop.ini`) are skipped; other hidden files are kept. While a big selection is read, the drop zone shows "Reading files… {n} so far". Each folder is one row with one remove button. More than 20 loose files work the same way, as one "Files" row.
3. Before any file is sent, the server checks, in order: Turnstile, the password (at most 10 wrong tries per address per 15 minutes), the expiry and limit choices, the file count and total size, at most 5 uploads in progress per address, and space. Everything stored plus uploads in progress must fit within `MAX_TOTAL_SIZE` and the free disk space. An upload that sends nothing for an hour stops holding its full space.
4. Large files are sent in 16 MB pieces. Small files are sent together, up to 16 MB or 1,000 files per request, each named only by its number in the upload, never by its path. The browser sends `PARALLEL_UPLOADS` pieces or batches at once (4 by default). Before gzipping a piece or batch, the browser compresses 8 small slices from across it as a test. If they shrink below 85% of their size, the whole piece is gzipped and sent that way if it came out smaller; otherwise it goes as it is. This skips data that is already compressed (video, photos, zips) whatever the file is called, and still compresses files like disk images and uncompressed video. The server stops unpacking once a piece goes past the size it should be, and rejects anything with a bad checksum. If the connection drops, the browser asks where it left off (for a batch, which files arrived) and carries on, even after a server restart.
5. When every file has arrived, the folder is moved into place in one step. The uploader gets the link ("Files sent" with `PUBLIC_LINKS=false`), and the team email goes out in the background. With the malware check on, the email waits for the check, but the link works right away.

"Cancel upload" deletes everything sent so far.

## Storage

- Each upload is a folder named `YYYY-MM-DD_{id}` in `DATA_DIR`, dated in `TZ`. The id is 12 random letters and numbers.
- Dropoff finds an upload by the `_{id}` at the end of the folder name, so the date part can be renamed. Folders without a `.meta.json` are ignored.
- File names are cleaned so they're safe on any system: no `..`, slashes, or control characters, Windows-reserved names (`CON`, `NUL`…) renamed, names up to 255 bytes and paths up to 1,024. A duplicate becomes `name (2).ext`. Leading dots are kept, so hidden files stay hidden files.
- Names starting with `.meta.` or `.upload.` at the top of an upload are Dropoff's own. An uploaded file with such a name gets a `_` in front, and those names are never served or listed.
- An upload in progress lives in `DATA_DIR/.incoming/{upload id}`. Its settings are in `.upload.json` and its file list in `.upload.idx`, a small binary index the server reads one entry at a time, so large uploads don't cost memory on every request. Every entry read from it is checked again before use.
- `.meta.json` holds the link's settings, its download count, and the uploader's details. It's always replaced in one step, so it's never half written.

  ```json
  {
    "id": "k7f2x9QmT4pL",
    "created": "2026-12-12T15:58:04-07:00",
    "expires": "2026-12-19T15:58:04-07:00",
    "download_limit": 10,
    "downloads": 3,
    "limit_reached": null,
    "uploader": {
      "ip": "203.0.113.24",
      "location": "Denver, US",
      "device": "Safari on iPhone",
      "language": "en-US"
    }
  }
  ```

  A `download_limit` of 0 means unlimited. It can also hold: hashes of the team's email keys (`delete_key_sha256`, `review_keys_sha256`; the keys themselves are never stored), `paused` (reported or blocked by the malware check), `paused_for_malware`, `kept_available` (the team chose Keep available), and `checking` (malware check running).
- The download page lists what's actually in the folder, so files added or removed by hand show up. Hidden files are included.

## Downloads

- Files are always sent as downloads, never opened in the browser, so an uploaded web page can't run on the site.
- Zips are built as they're sent, without compression, and can't be resumed.
- One download is one file, one folder zip, or the all-files zip. Resuming a file from the same address within 24 hours doesn't count again. A resume from a different address does count, so the limit can't be dodged.
- The page shows the first 100 files of each folder, then "Show 100 more · {n} left", which loads the next ones without counting a download. More than 20 loose files are one "Files" row that opens like a folder.
- New downloads stop when the link expires, reaches its limit, or is paused by a report or the malware check. A download already in progress can finish within an hour after the link expires or hits its limit.
- A paused link shows "This link is under review". An expired or used-up link shows "no longer available".

## Reports

- Every download page has "Report this link". The reporter picks a reason from a list: malware or a virus, phishing or a scam, copyright infringement, illegal content, or something else. There's no free text box, so nobody can use a report to send the team messages.
- The first report pauses the link right away.
- With email on, the team gets an email with the reason, who reported it, the uploader's details, the server folder, and **Delete files** and **Keep available** buttons.
- Without email, nothing is sent. The link stays paused until it expires or its folder is deleted.
- Once the team chooses Keep available, later reports still email them but don't pause the link.
- Limits: 10 reports an hour per address, and 3 report emails a day per link.

## Public links

With `PUBLIC_LINKS=false`, uploaders see "Files sent" instead of a link and can't pick a download limit (the default is used). The team gets the link by email when email is on, and the files are always in the server folder.

## Malware check

With `MALWARE_CHECK=true`, each file's fingerprint (SHA-256) is looked up in Team Cymru's Malware Hash Registry, over HTTPS through Cloudflare's DNS. Files never leave the server. Empty files are skipped, because the registry lists the empty-file fingerprint as malware.

- The link works while the check runs. Files are checked 4 at a time, one upload at a time; identical files are looked up once. Hidden files are checked too.
- If any file matches, the link is paused and the team gets "Upload blocked: known malware" with **Delete files** and **Unblock** buttons, instead of the upload email. Nothing is deleted unless the team chooses to. Unblocking doesn't stop later reports from pausing the link. Without email, the link stays paused until it expires.
- Otherwise the upload email says "No known malware found", or "Couldn't check {n} files" if lookups failed. Each lookup is tried twice. After 10 files fail in a row, the check stops and the rest count as not checked, never as clean.
- Emails and pages never name the registry.
- If Dropoff restarts during a check, the check runs again at startup. That upload email has no delete link, because the key was never stored.

## Cleanup

At startup and every 5 minutes, Dropoff deletes uploads an hour after they expire or reach their download limit, and unfinished uploads with no activity for 24 hours.

## Emails

Same dark design as the site, plus a plain-text version. Sent in the background to everyone in `NOTIFY_EMAILS`. A failed email never affects the upload.

- **New upload** (`New upload: {n} files ({size})`): the files (the first 10 rows, then "…and {n} more files, {size}"), a button to the download page, the expiry, the limit, the uploader's details, the malware check result, and the server folder. It ends with "Not expected, or looks like abuse? Delete these files". Each upload has its own secret key in that link, and only its hash is stored.
- **Link reported**: see Reports.
- **Upload blocked**: see Malware check.
- **Storage full** (`Action needed: storage is full`): when an upload is turned away for lack of space, at most every 6 hours. Shows the turned-away upload, how full storage is, and what expires next.
- Footer: "You're receiving this because your address is on the notification list for [Brand name]." With the default name, the site address is used instead.

## Uploader details

Saved with each upload and shown in emails: IP address, location (city and country from Cloudflare, only with `TRUSTED_PROXY=true`), device ("Chrome on Windows"), and language. With `TRUSTED_PROXY=true`, the IP address comes from Cloudflare's or the proxy's header. Only the entry the proxy added is trusted, since the others can be faked.

## Security and privacy

- Strict security headers: pages can only load from the site itself, Cloudflare Turnstile, Matomo, and HTTPS images (for the logo), and can't be shown inside other sites.
- Timeouts allow slow uploads and downloads, but stop anyone from tying up the server by sending a request very slowly.
- Shortcuts (symlinks) inside an upload folder are never followed.
- The upload password is never logged or stored.
- Logs: startup, uploads, downloads, refusals, deletions, reports, team actions, and malware check results. Never passwords or keys.

## Analytics and search engines

- **Matomo**, when set, records page views and downloads. Download pages are recorded as `/d/[share]`, so links never reach Matomo.
- Search engines are kept out by default (`robots.txt` plus noindex). `ALLOW_INDEXING=true` opens up the upload page only; download pages are never indexed.

## UI

- Dark only. Background `#0B0D11`, cards `#14171D`, inputs `#1B1F27`, borders `#262B35`/`#343A46`, text `#F3F4F6`, secondary text `#A1A8B3`/`#8A919C`, success `#6EE7B7`.
- `BRAND_COLOR` for the main buttons, drop-zone tint, and folder icons. Link text uses a lighter version of it so it stays readable on dark.
- Fonts: the device's own system fonts (no font files, no web font requests). Text uses `system-ui`; sizes, links, and IDs use `ui-monospace`.
- File-type badges: ZIP amber, PDF red, video violet, image green, other gray, folder in the brand color.
- Touch targets at least 44 px; text contrast at least 4.5:1; works from phone width up.
- Header: `LOGO_URL` if set, otherwise a brand-color mark (an arrow into a tray). Emails show the same mark as a PNG from `/mark.png`, drawn at startup in `BRAND_COLOR`, because email apps don't show SVG with `BRAND_NAME`. Footer: `FOOTER_TEXT`/`FOOTER_URL` if set, then a "Powered by Dropoff" link to the GitHub repo, always shown.

## Copy

Two wordings, depending on `BRAND_NAME`. When it is changed from the default, copy names the brand as the site owner ("Acme has been notified", "Contact Acme."). When it is still "Dropoff", the software's own name, copy speaks as "we" and points to the person who shared the page, so it never sounds like the Dropoff project is involved. Below, [Brand name] lines show the custom wording, then the default.

**Upload**
- Heading: "Share files"
- Subheading: "Upload large files and folders and get a link to share. Links expire automatically."
- Drop zone: "Drop files or folders here" (on touch screens: "Choose what to share") / "Up to {MAX_UPLOAD_SIZE} and {MAX_FILES_PER_UPLOAD} files per upload" / "Choose files" / "Choose folder"
- List header: "{n} items · {n} files" with the total size
- "Link expires after", "Download limit" (with "Unlimited" for 0)
- "Upload password", placeholder "Enter the upload password", help "Don't have it? Contact [Brand name]." / "Don't have it? Ask the person who sent you here."
- The password field tells password managers to ignore it (`autocomplete="off"`, plus the 1Password, LastPass, Bitwarden, and Dashlane opt-out attributes): it is a shared upload code, not an account login.
- From a link: "Password added from your link"
- Button: "Upload {n} files"

**Uploading**
- Heading: "Uploading {n} files", then "Upload complete"
- "Please keep this page open. If your connection drops, the upload will resume automatically."
- Status: "{done} of {total} · {speed} · ~{n} min left"
- "Cancel upload"; when done: "Opening your link…"

**Link ready**
- "Your link is ready" / "Anyone with this link can download the files until it expires."
- "Download link", "Copy" → "Copied"
- Files, Expires, Download limit, Notification: "[Brand name] has been notified" / "We've been notified"
- "Scan to open on a phone", "Send more files", "Open download page"

**With `PUBLIC_LINKS=false`**
- Upload subheading: "Upload large files and folders to send them to [Brand name]. Files are removed automatically." / "...to send them to us. ..."
- "Files are removed after" instead of "Link expires after"; no download limit. When done: "Finishing up…"
- "Files sent" / "[Brand name] has been notified and can download them now." / "We've been notified and can download them now." Without email: "Your files were uploaded to [Brand name]." / "Your files were uploaded."
- Details: Files, Removed. Then "Send more files".

**Download**
- "Files shared with you"; chips "{n} files · {size}", "Expires in {time}", "{n} of {limit} downloads left" (no limit chip when unlimited)
- "Download all (.zip)", "Download folder (.zip)", "Show {n} more files"
- On phones: "Files download directly to your device. Large downloads resume automatically if the connection drops."
- "Report this link"

**Report**
- "Report this link" / "Tell [Brand name] if these files look like malware, phishing, or something that shouldn't be shared. Downloads pause right away while they take a look." / "Tell us if ... while we take a look."
- "What's wrong?" with "Choose a reason" until one is picked, button "Report". Sent with no reason: "Choose what's wrong with these files."
- Sent: "Thanks for the report" / "Downloads are paused while [Brand name] takes a look." / "...while we take a look." If the team kept the link: "[Brand name] has been notified." / "We've been notified."
- Paused link: "This link is under review" / "Someone reported this link, so downloads are paused while [Brand name] takes a look. Please try again later." / "...while we take a look. ..."
- Too many: "You've sent a lot of reports. Please try again in an hour."

- Blocked by the malware check: "This link is under review" / "Downloads are paused while [Brand name] takes a look. Please try again later." / "...while we take a look. ..."

**Team pages** (from email links; each asks before acting)
- "Delete these files?" / "{n} files ({size}), uploaded {date} at {time}. The download link stops working right away. This can't be undone." / "Delete files" / then "Files deleted"
- "Keep these files available?" / "... Downloads start again. If someone reports it again, you'll get another email, but the link won't pause." / "Keep available" / then "Downloads are back on"
- "Unblock these files?" / "{n} files ({size}), uploaded {date}. The malware check matched some of them to a list of known malware. Unblock only if you're sure it's a mistake. Downloads start again." / "Unblock"

**No longer available**
- "This link is no longer available"
- "Shared files are removed after a set time or number of downloads. Please ask the sender for a new link."

**Errors**
- Wrong password: "That password isn't correct. Please check it and try again."
- Too many password attempts: "Too many attempts. Please wait a few minutes and try again."
- Too large: "This upload is {size}. The limit is {MAX_UPLOAD_SIZE} per upload."
- Too many files: "This upload has {n} files. The limit is {MAX_FILES_PER_UPLOAD} per upload. Please zip the folder or split it into smaller uploads."
- Storage full: "We can't accept uploads right now. Please try again later."
- Too many uploads in progress: "You have too many uploads in progress. Please finish or cancel one, then try again."
- Turnstile failed: "We couldn't verify your browser. Please refresh the page and try again."
- Connection lost: "Connection lost. Retrying…"
- Anything else: "Something went wrong. Please try again."


## Build and deploy

- Go 1.27.5 or newer. Dropoff builds into one static program in a small distroless image that runs as a non-root user. The image has a built-in health check: `dropoff healthcheck` asks the server's `/healthz` page, since the image has no shell or curl. Set `user:` in compose so files belong to your server user.
- Run it locally with `BASE_URL=http://localhost:8080 DATA_DIR=./data go run .`.
- GitHub Actions run `go vet`, the tests (with the race detector), and a vulnerability check, then publish the image. A version tag (`v2026.12.0`) publishes the image as `2026.12.0` and `latest`, so `latest` is always the newest release. Each push to `main` publishes the `main` image. Every week the newest release is rebuilt as `latest`, so Go and base image fixes arrive even without code changes; version images aren't rebuilt. Versions are year, month (no leading zero), and the release that month, starting at 0.
- Dependabot suggests updates for Go modules, base images, and Actions.
- `docker-compose.yml` is the example config, with every setting visible. No `.env` file.
- Tests (`go test ./...`) cover settings, file name cleaning, download counting, expiry and cleanup, the storage cap, the upload API, batches, and resuming, hostile file names and requests, damaged index files, gzip bombs, hidden files, reports, `PUBLIC_LINKS=false`, the malware check (with a fake registry), and the email icon.

## Not included

Encryption, accounts or an admin panel, per-link passwords, previews, archiving instead of deleting, translations, and a light theme.
