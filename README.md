<p align="center">
  <img src="docs/images/header.png" alt="Dropoff: simple file sharing you host yourself" width="100%">
</p>

<p align="center">
  <a href="#on-truenas"><img src="docs/images/truenas-badge.png" alt="Available on TrueNAS" height="44"></a>
</p>

# Dropoff: self-hosted file sharing

Dropoff is simple file sharing you host yourself, a lightweight alternative to WeTransfer and Firefox Send. Upload large files or whole folders, get a link to share, and Dropoff deletes them after a set time or number of downloads. It runs as one small Docker image, with no database.

It's built for both business and personal use: send work to clients, collect files from customers, or share photos with family.

- No accounts to manage. You set everything up in one file.
- Uploads are saved as normal folders on your server, with their original names.
- Big uploads pick up where they left off if the connection drops. Downloads work on phones too.
- Your team gets an email for every upload.
- Built with security in mind: random links that expire, an optional upload password, bot protection, a malware check, and a report button on every link.
- Use your own name, color, and logo.
- Runs anywhere Docker does, and it's in the TrueNAS app catalog.

> Files are not encrypted. Anyone with a link can download the files until it expires, so always run Dropoff over HTTPS.

## Screenshots

**Drop in files or whole folders.** Uploads resume if the connection drops.

<img src="docs/images/upload.png" alt="Dropoff upload page with four files and folders chosen, an expiry, and a download limit" width="720">

**Get a link and a QR code to share.**

<img src="docs/images/link-ready.png" alt="Dropoff link-ready page with the download link, a Copy button, and a QR code" width="720">

**Download one file, a folder, or everything as a zip,** on a computer or a phone.

<img src="docs/images/download.png" alt="Dropoff download page on a computer and on a phone" width="720">

**Your team gets an email for every upload,** with a link to delete it.

<img src="docs/images/email.png" alt="Dropoff upload notification email with the file list, uploader details, and a delete link" width="720">

**Anyone can report a link** by picking what's wrong. Downloads pause until your team decides.

<img src="docs/images/report.png" alt="Dropoff report page with a list of reasons and a Report button" width="720">

## Small and simple

Dropoff is one small program and a folder. There's no database to run alongside it.

- About a 5 MB download, and it uses about 15 MB of memory.
- Each upload's settings are kept in a small file next to its files.
- Written in Go, with just one outside library (for QR codes).

## Getting started

1. Download [docker-compose.yml](docker-compose.yml) and set `BASE_URL` to the address people will use, like `https://files.example.com`.
2. Run `docker compose up -d`.
3. Open `http://localhost:8080` to try it. For real use, put it behind HTTPS, for example with a reverse proxy or a Cloudflare Tunnel.

If your compose file has passwords in it, keep it private.

The `latest` image always has the newest release and is rebuilt every week with security fixes. To stay on one version, use its number instead, like `ghcr.io/austinclamon/dropoff:2026.12.0`. Versions are numbered by year and month, then the release that month, so `2026.12.1` is the second release of December 2026. Version images aren't rebuilt, so they don't get those weekly fixes. The `main` image has changes that aren't released yet, for trying them early.

### On TrueNAS

Dropoff is in the TrueNAS Community app catalog. In TrueNAS, go to **Apps**, click **Discover Apps**, search for Dropoff, and click **Install**. Fill in the Base URL, and optionally an upload password. Any other setting below can go under Additional Environment Variables.

## Settings

Settings go in the `environment` section of your compose file. Only `BASE_URL` is required; everything else has a sensible default. Sizes look like `500MB`, `100GB`, or `1TB`, and times like `30m`, `12h`, or `7d`.

### Basics

| Setting | Default | What it does |
|---|---|---|
| `BASE_URL` | *(required)* | The address people use to reach Dropoff, like `https://files.example.com`. |
| `PORT` | `8080` | The port Dropoff listens on. |
| `DATA_DIR` | `/data` | The folder where uploads are saved. |
| `TZ` | `UTC` | Your time zone, like `America/Chicago`. Used for folder names and times in emails. |

### Your brand

| Setting | Default | What it does |
|---|---|---|
| `BRAND_NAME` | `Dropoff` | Your name, shown in the header, page titles, and emails. Once you change it, pages speak for you ("Contact Acme"). |
| `BRAND_COLOR` | `#2563EB` | The color of buttons and highlights. Pick one dark enough for white text. |
| `LOGO_URL` | | Your logo for the header and emails. Use a light version, since the background is dark. |
| `FAVICON_URL` | *(made for you)* | The browser tab icon. If you don't set one, it's made in your brand color. |
| `FOOTER_TEXT`, `FOOTER_URL` | | Text at the bottom of every page, with an optional link. |

### Limits

| Setting | Default | What it does |
|---|---|---|
| `MAX_UPLOAD_SIZE` | `10GB` | The largest upload, all files together. |
| `MAX_FILES_PER_UPLOAD` | `1000` | The most files in one upload. `0` means no limit. |
| `PARALLEL_UPLOADS` | `4` | How many files or batches of small files a browser sends at once, from 1 to 16. Lower it if your server or connection is slow. |
| `MAX_TOTAL_SIZE` | `100GB` | The most space Dropoff will use. When it's full, new uploads are turned away and you get an email. `0` means no limit. |
| `EXPIRY_OPTIONS`, `DEFAULT_EXPIRY` | `1h,1d,7d,30d`, `7d` | How long a link can last, and which choice is picked to start. |
| `DOWNLOAD_LIMIT_OPTIONS`, `DEFAULT_DOWNLOAD_LIMIT` | `1,5,10`, `10` | How many downloads a link can allow, and which choice is picked to start. Add `0` to offer Unlimited. |

### Protection

| Setting | Default | What it does |
|---|---|---|
| `UPLOAD_PASSWORD` | | Require a password to upload. See [Password links](#password-links). |
| `TURNSTILE_SITE_KEY`, `TURNSTILE_SECRET_KEY` | | Cloudflare Turnstile keys, to keep bots out. Set both to turn it on. |
| `TRUSTED_PROXY` | `false` | Set to `true` if Dropoff is behind Cloudflare or a reverse proxy, so it sees visitors' real IP addresses. Otherwise leave it `false`. On Cloudflare, also turn on **Add visitor location headers** (your domain > **Rules** > **Settings** > **Managed Transforms**) to show uploaders' city and country in emails. |
| `PUBLIC_LINKS` | `true` | Set to `false` so uploaders don't get a link. See [Stopping abuse](#stopping-abuse). |
| `MALWARE_CHECK` | `false` | Set to `true` to check uploads for known malware. Team Cymru's list is free for non-commercial use, so businesses should check [their terms](https://team-cymru.com/mhr) first. See [Stopping abuse](#stopping-abuse). |

### Email

Email turns on once `SMTP_HOST`, `SMTP_FROM`, and `NOTIFY_EMAILS` are all set.

| Setting | Default | What it does |
|---|---|---|
| `SMTP_HOST` | | Your mail server. |
| `SMTP_PORT` | `587` | Your mail server's port. |
| `SMTP_TLS` | `starttls` | How to connect: `starttls`, `tls`, or `none`. |
| `SMTP_USERNAME`, `SMTP_PASSWORD` | | Your mail server login, if it needs one. |
| `SMTP_FROM` | | Who emails come from, like `Dropoff <no-reply@example.com>`. |
| `NOTIFY_EMAILS` | | Who gets emails about uploads, reports, and full storage. Separate addresses with commas. |

### Extras

| Setting | Default | What it does |
|---|---|---|
| `MATOMO_URL`, `MATOMO_SITE_ID` | | Matomo analytics. Set both to turn it on. |
| `ALLOW_INDEXING` | `false` | Let search engines list your upload page. Download pages are never listed. |

## Password links

If you set `UPLOAD_PASSWORD`, you can share a link that fills in the password for people: `https://files.example.com/#key=YOUR-PASSWORD`. The password never shows up in your server's logs. Anyone with this link can upload, so share it as carefully as the password itself.

## Stopping abuse

If your Dropoff is open to the public, these features help stop people misusing it.

**Delete from the email.** Every upload email has a "Delete these files" link. You confirm on the next page, so nothing gets deleted by accident.

**Reports.** Every download page has a "Report this link" button. When someone reports a link, downloads pause right away. If email is on, you get an email with two buttons: **Delete files** or **Keep available**. If you keep it, later reports still email you but don't pause it again. Without email, a reported link stays paused until it expires. Reports are limited, so nobody can flood your inbox.

**Malware check** (`MALWARE_CHECK=true`). Dropoff checks each uploaded file against [Team Cymru's free list of known malware](https://team-cymru.com/mhr). If any file is on the list, downloads pause, like a reported link, and you get an email with two buttons: **Delete files** or **Unblock**. Nothing is deleted unless you choose to, so a mistaken match costs nothing. Without email, the link stays paused until it expires.
- Your files stay on your server. Dropoff only sends a fingerprint of each file, over HTTPS.
- The link works right away while the check runs in the background. The upload email waits for the result.
- It only catches files already known to be malware, so it's an extra safety net, not a guarantee.
- It's off unless you turn it on, because it contacts an outside service. Team Cymru's list is free for non-commercial use.

**Keep links private** (`PUBLIC_LINKS=false`). Uploaders see "Files sent" instead of a link, so nobody can use your site to share files with other people. You get the link by email, and the files are always in your server folder.

## Where files are stored

Each upload is a normal folder named with its date and link, like `2026-12-12_k7f2x9QmT4pL`. Inside are the files with their original names, plus a small `.meta.json` file Dropoff uses to keep track of the link.

Hidden files (names starting with a dot, like `.env` or `.git`) are kept, listed, and checked for malware like any other file. System clutter like `.DS_Store`, `Thumbs.db`, and `desktop.ini` is left out. An uploaded file can't take the place of Dropoff's own files: one named like them at the top of the upload gets a `_` in front.

- Dropoff deletes each folder on its own, about an hour after its link expires.
- To remove a link early, just delete its folder.
- If storage reaches `MAX_TOTAL_SIZE`, new uploads are turned away until older ones expire, and you get an email (at most every 6 hours).

**Using Cloudflare?** Turn on **Add visitor location headers** under **Rules** > **Settings** > **Managed Transforms** to see where uploaders are (city and country) in emails. It needs `TRUSTED_PROXY=true`. Cloudflare's upload size limit doesn't matter, because Dropoff sends large files in small pieces.

## Thanks

Dropoff is inspired by [Firefox Send](https://en.wikipedia.org/wiki/Firefox_Send), which showed how simple sharing a file could be. When Mozilla shut it down in 2020, [timvisee/send](https://github.com/timvisee/send) kept it alive for everyone who still needed it.

A big thank you to the Firefox Send team at Mozilla for creating it, and to timvisee and everyone who has maintained, contributed to, and hosted Send over the years. Your work has made life a little easier for so many people. Dropoff is a small project of its own, built in the spirit of what you created.

Built by [@austinclamon](https://github.com/austinclamon). MIT licensed, see [LICENSE](LICENSE). How it works and why: [docs/SPEC.md](docs/SPEC.md).

Dropoff was created with the help of AI. Every decision was overseen and reviewed by a human.
