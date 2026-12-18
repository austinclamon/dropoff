// Dropoff upload page: choose files, upload in resumable chunks, show the link.
(function () {
  "use strict";

  var app = document.getElementById("app");
  if (!app) return;
  var MAX_SIZE = Number(app.dataset.maxSize);
  var MAX_LABEL = app.dataset.maxLabel;
  var MAX_FILES = Number(app.dataset.maxFiles);
  var JUNK = [".ds_store", "thumbs.db", "desktop.ini"];
  var PARALLEL = Number(app.dataset.parallel) || 4;
  // More loose files than this show as one row, like a folder.
  var LOOSE_MAX = 20;
  // Before compressing a piece, 8 slices of 8 KB from across it are
  // compressed as a test. If they don't shrink below 85%, the piece is most
  // likely compressed already (video, photos, zips) and goes as it is.
  var SAMPLE_SLICES = 8;
  var SAMPLE_SIZE = 8192;
  var SAMPLE_MAX = 0.85;
  var CAN_GZIP = typeof CompressionStream === "function" && typeof Response === "function" &&
    typeof Blob !== "undefined" && typeof Blob.prototype.stream === "function";

  var MSG = {
    generic: "Something went wrong. Please try again.",
    connection: "Connection lost. Retrying…",
    gone: "This upload is no longer available. Please start again.",
  };

  var $ = function (id) { return document.getElementById(id); };
  var form = $("upload-form");
  var drop = $("drop");
  var fileInput = $("file-input");
  var folderInput = $("folder-input");
  var listWrap = $("list-wrap");
  var list = $("list");
  var submit = $("submit");
  var formError = $("form-error");
  var password = $("password");

  // Each entry: { file: File, path: "folder/name.ext" }
  var entries = [];
  var passwordFromLink = false;

  // ---------- Formatting (matches the server) ----------

  function plural(n, one, many) {
    return n === 1 ? "1 " + one : n.toLocaleString("en-US") + " " + many;
  }

  function formatSize(n) {
    if (n < 1024) return plural(n, "byte", "bytes");
    var units = ["KB", "MB", "GB", "TB", "PB"];
    var v = n, unit = "";
    for (var i = 0; i < units.length; i++) {
      v /= 1024;
      unit = units[i];
      if (v < 1024) break;
    }
    if (v < 100) return String(Math.round(v * 10) / 10) + " " + unit;
    return Math.round(v) + " " + unit;
  }

  function formatSpeed(bps) {
    return formatSize(bps) + "/s";
  }

  function formatLeft(sec) {
    if (!isFinite(sec) || sec <= 0) return "";
    if (sec < 60) return "less than a minute left";
    var min = Math.round(sec / 60);
    if (min < 120) return "~" + min + " min left";
    return "~" + Math.round(min / 60) + " hours left";
  }

  function kind(name) {
    var dot = name.lastIndexOf(".");
    var ext = dot > 0 ? name.slice(dot + 1).toLowerCase() : "";
    var k = "other";
    if (/^(zip|7z|rar|gz|tgz|tar|bz2|xz|zst)$/.test(ext)) k = "zip";
    else if (ext === "pdf") k = "pdf";
    else if (/^(mp4|mov|m4v|avi|mkv|webm|wmv|mts|mpg|mpeg)$/.test(ext)) k = "video";
    else if (/^(jpg|jpeg|png|gif|heic|heif|webp|tif|tiff|bmp|raw|dng|cr2|cr3|nef|arw|svg)$/.test(ext)) k = "image";
    var badge = ext && ext.length <= 4 ? ext.toUpperCase() : "FILE";
    return { kind: k, badge: badge };
  }

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  var SVG_NS = "http://www.w3.org/2000/svg";
  function icon(paths, size, strokeWidth) {
    var svg = document.createElementNS(SVG_NS, "svg");
    svg.setAttribute("class", "icon");
    svg.setAttribute("width", size);
    svg.setAttribute("height", size);
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("fill", "none");
    svg.setAttribute("stroke", "currentColor");
    svg.setAttribute("stroke-width", strokeWidth || 2);
    svg.setAttribute("stroke-linecap", "round");
    svg.setAttribute("stroke-linejoin", "round");
    svg.setAttribute("aria-hidden", "true");
    paths.forEach(function (d) {
      var p = document.createElementNS(SVG_NS, "path");
      p.setAttribute("d", d);
      svg.appendChild(p);
    });
    return svg;
  }
  var FOLDER = ["M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"];
  var FILES = ["M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z", "M14 2v6h6"];
  var CLOSE = ["M18 6L6 18", "M6 6l12 12"];
  var CHECK = ["M20 6L9 17l-5-5"];

  // ---------- Grouping: top-level files and folders ----------

  // groupBy puts items (with .path and a size) into top-level folders and
  // loose files. Past LOOSE_MAX loose files, they become one "Files" row.
  function groupBy(items, sizeOf) {
    var out = [];
    var byFolder = {};
    var loose = [];
    var looseAt = -1;
    items.forEach(function (e) {
      var slash = e.path.indexOf("/");
      if (slash < 0) {
        if (looseAt < 0) looseAt = out.length;
        loose.push(e);
        return;
      }
      var top = e.path.slice(0, slash);
      var g = byFolder[top];
      if (!g) {
        g = byFolder[top] = { name: top, folder: true, files: [], size: 0 };
        out.push(g);
      }
      g.files.push(e);
      g.size += sizeOf(e);
    });
    if (!loose.length) return out;
    var looseRows;
    if (loose.length > LOOSE_MAX) {
      var g = { name: "Files", loose: true, files: loose, size: 0 };
      loose.forEach(function (e) { g.size += sizeOf(e); });
      looseRows = [g];
    } else {
      looseRows = loose.map(function (e) { return { name: e.path, folder: false, files: [e], size: sizeOf(e) }; });
    }
    return out.slice(0, looseAt).concat(looseRows, out.slice(looseAt));
  }

  function groups() {
    return groupBy(entries, function (e) { return e.size; });
  }

  function totalSize() {
    return entries.reduce(function (t, e) { return t + e.size; }, 0);
  }

  function badgeFor(g, small) {
    var b = el("div", "badge" + (small ? " badge-sm" : ""));
    if (g.folder || g.loose) {
      b.classList.add("badge-folder");
      b.appendChild(icon(g.folder ? FOLDER : FILES, small ? 16 : 20));
    } else {
      var k = kind(g.name);
      b.classList.add("badge-" + k.kind);
      b.textContent = k.badge;
    }
    return b;
  }

  // ---------- File list ----------

  function render() {
    list.textContent = "";
    var gs = groups();
    gs.forEach(function (g) {
      var li = el("li", "row");
      var main = el("div", "row-main");
      main.appendChild(badgeFor(g));
      var text = el("div", "row-text");
      text.appendChild(el("div", "row-name", g.name));
      var detail = formatSize(g.size);
      if (g.folder) detail = "Folder · " + plural(g.files.length, "file", "files") + " · " + detail;
      if (g.loose) detail = plural(g.files.length, "file", "files") + " · " + detail;
      text.appendChild(el("div", "row-detail", detail));
      main.appendChild(text);
      var rm = el("button", "row-remove");
      rm.type = "button";
      rm.setAttribute("aria-label", "Remove " + g.name);
      rm.appendChild(icon(CLOSE, 16));
      rm.addEventListener("click", function () {
        var gone = new Set(g.files);
        entries = entries.filter(function (e) { return !gone.has(e); });
        render();
      });
      main.appendChild(rm);
      li.appendChild(main);
      list.appendChild(li);
    });

    var n = entries.length;
    listWrap.hidden = n === 0;
    $("list-count").textContent = plural(gs.length, "item", "items") + " · " + plural(n, "file", "files");
    $("list-size").textContent = formatSize(totalSize());
    $("submit-label").textContent = n > 0 ? "Upload " + plural(n, "file", "files") : "Upload files";

    var problem = "";
    var total = totalSize();
    if (MAX_FILES > 0 && n > MAX_FILES) {
      problem = "This upload has " + n.toLocaleString("en-US") + " files. The limit is " +
        MAX_FILES.toLocaleString("en-US") + " per upload. Please zip the folder or split it into smaller uploads.";
    } else if (total > MAX_SIZE) {
      problem = "This upload is " + formatSize(total) + ". The limit is " + MAX_LABEL + " per upload.";
    }
    showError(formError, problem);
    submit.disabled = n === 0 || problem !== "";
  }

  function showError(node, msg) {
    if (!node) return;
    node.textContent = msg || "";
    node.hidden = !msg;
  }

  function isJunk(path) {
    var name = path.split("/").pop().toLowerCase();
    return JUNK.indexOf(name) >= 0;
  }

  // add reads each file's size in batches, showing a count between them: on a
  // network drive the first look at a file's size can take a millisecond.
  function add(newEntries) {
    var i = 0;
    submit.disabled = true;
    (function batch() {
      var end = Math.min(i + 500, newEntries.length);
      for (; i < end; i++) {
        var e = newEntries[i];
        if (isJunk(e.path)) continue;
        e.size = e.file.size;
        entries.push(e);
      }
      if (i < newEntries.length) {
        setReading(true, i);
        setTimeout(batch, 0);
        return;
      }
      setReading(false);
      render();
    })();
  }

  // ---------- Choosing files ----------

  // "Reading files…" shows while the browser gathers a big selection. A count
  // shows when the page can see it (drag and drop); the file pickers don't
  // tell the page anything until they're done.
  var picking = null;
  var pickTimer = 0;
  function setReading(on, count) {
    drop.classList.toggle("reading", on);
    $("reading-count").textContent = on && count ? count.toLocaleString("en-US") + " so far" : "";
  }
  function pickDone() {
    picking = null;
    clearTimeout(pickTimer);
    setReading(false);
  }
  function pick(input) {
    pickDone();
    picking = input;
    input.click();
  }
  // Focus comes back when the picker closes; if no files have arrived a moment
  // later, the browser is still reading them.
  window.addEventListener("focus", function () {
    if (!picking) return;
    clearTimeout(pickTimer);
    pickTimer = setTimeout(function () { if (picking) setReading(true, 0); }, 400);
  });
  [fileInput, folderInput].forEach(function (input) {
    input.addEventListener("cancel", pickDone);
  });

  $("choose-files").addEventListener("click", function () { pick(fileInput); });
  $("choose-folder").addEventListener("click", function () { pick(folderInput); });

  fileInput.addEventListener("change", function () {
    pickDone();
    add(Array.prototype.map.call(fileInput.files, function (f) { return { file: f, path: f.name }; }));
    fileInput.value = "";
  });

  folderInput.addEventListener("change", function () {
    pickDone();
    add(Array.prototype.map.call(folderInput.files, function (f) {
      return { file: f, path: f.webkitRelativePath || f.name };
    }));
    folderInput.value = "";
  });

  ["dragenter", "dragover"].forEach(function (t) {
    drop.addEventListener(t, function (ev) {
      ev.preventDefault();
      drop.classList.add("dragging");
    });
  });
  ["dragleave", "dragend"].forEach(function (t) {
    drop.addEventListener(t, function (ev) {
      if (!drop.contains(ev.relatedTarget)) drop.classList.remove("dragging");
    });
  });
  // Dropping anywhere else on the page shouldn't open the file in the browser.
  window.addEventListener("dragover", function (ev) { ev.preventDefault(); });
  window.addEventListener("drop", function (ev) { ev.preventDefault(); });

  drop.addEventListener("drop", function (ev) {
    ev.preventDefault();
    drop.classList.remove("dragging");
    var items = ev.dataTransfer.items;
    if (items && items.length && items[0].webkitGetAsEntry) {
      var roots = [];
      for (var i = 0; i < items.length; i++) {
        var entry = items[i].kind === "file" && items[i].webkitGetAsEntry();
        if (entry) roots.push(entry);
      }
      found = 0;
      setReading(true, 0);
      Promise.all(roots.map(function (r) { return walk(r, ""); })).then(function (lists) {
        add([].concat.apply([], lists)); // add clears "Reading files…" when it's done
      });
    } else {
      add(Array.prototype.map.call(ev.dataTransfer.files, function (f) { return { file: f, path: f.name }; }));
    }
  });

  var found = 0;
  var countShown = 0;
  function counted() {
    found++;
    var now = Date.now();
    if (now - countShown > 150) {
      countShown = now;
      setReading(true, found);
    }
  }

  function walk(entry, prefix) {
    if (entry.isFile) {
      return new Promise(function (resolve) {
        entry.file(function (f) { counted(); resolve([{ file: f, path: prefix + entry.name }]); }, function () { resolve([]); });
      });
    }
    if (!entry.isDirectory) return Promise.resolve([]);
    var reader = entry.createReader();
    var all = [];
    return new Promise(function (resolve) {
      // readEntries returns results in batches; keep reading until empty.
      (function next() {
        reader.readEntries(function (batch) {
          if (!batch.length) {
            Promise.all(all.map(function (c) { return walk(c, prefix + entry.name + "/"); })).then(function (lists) {
              resolve([].concat.apply([], lists));
            });
            return;
          }
          all = all.concat(Array.prototype.slice.call(batch));
          next();
        }, function () { resolve([]); });
      })();
    });
  }

  // ---------- Password from the link (#key=...) ----------

  function readKeyFromHash() {
    var hash = location.hash.replace(/^#/, "");
    if (!hash) return;
    var params = new URLSearchParams(hash);
    var key = params.get("key");
    if (key === null) return;
    // Remove it from the address bar right away.
    history.replaceState(null, "", location.pathname + location.search);
    if (!password) return;
    fetch("/api/password", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ password: key }),
    }).then(function (res) {
      if (res.status === 204) {
        password.value = key;
        password.readOnly = true;
        password.classList.add("from-link");
        passwordFromLink = true;
        $("password-help").hidden = true;
        $("password-ok").hidden = false;
        return;
      }
      return res.json().then(function (body) {
        passwordError(body.error || MSG.generic);
      });
    }).catch(function () {});
  }

  function passwordError(msg) {
    if (!password) return;
    password.classList.toggle("invalid", !!msg);
    if (msg) password.setAttribute("aria-invalid", "true");
    else password.removeAttribute("aria-invalid");
    password.setAttribute("aria-describedby", msg ? "password-error" : "password-help");
    showError($("password-error"), msg);
    $("password-help").hidden = !!msg;
    if (msg && passwordFromLink) {
      passwordFromLink = false;
      password.readOnly = false;
      password.value = "";
      password.classList.remove("from-link");
      $("password-ok").hidden = true;
    }
  }

  if (password) {
    password.addEventListener("input", function () { passwordError(""); });
  }
  readKeyFromHash();
  window.addEventListener("hashchange", readKeyFromHash);

  // ---------- Uploading ----------

  var job = null; // the upload in progress

  form.addEventListener("submit", function (ev) {
    ev.preventDefault();
    if (submit.disabled || job) return;
    start();
  });

  function turnstileToken() {
    if (!window.turnstile || !document.querySelector(".cf-turnstile")) return "";
    try { return window.turnstile.getResponse() || ""; } catch (e) { return ""; }
  }

  function resetTurnstile() {
    if (window.turnstile && document.querySelector(".cf-turnstile")) {
      try { window.turnstile.reset(); } catch (e) {}
    }
  }

  function start() {
    showError(formError, "");
    submit.disabled = true;
    var payload = {
      password: password ? password.value : "",
      turnstile: turnstileToken(),
      expiry: $("expiry").value,
      downloadLimit: Number($("limit").value),
      files: entries.map(function (e) { return { path: e.path, size: e.size }; }),
    };
    fetch("/api/uploads", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    }).then(function (res) {
      return res.json().catch(function () { return {}; }).then(function (body) {
        if (res.status === 201) return begin(body);
        submit.disabled = false;
        resetTurnstile();
        var msg = body.error || MSG.generic;
        if (res.status === 401 || (res.status === 429 && body.password)) passwordError(msg);
        else showError(formError, msg);
      });
    }).catch(function () {
      submit.disabled = false;
      showError(formError, MSG.generic);
    });
  }

  function begin(body) {
    var files = body.files.map(function (f, n) {
      return { n: n, path: f.path, size: f.size, file: entries[f.index].file, sent: 0, done: f.size === 0 };
    });
    job = {
      id: body.uploadId,
      chunk: body.chunkSize,
      packFiles: body.packFiles || 1,
      files: files,
      total: files.reduce(function (t, f) { return t + f.size; }, 0),
      xhrs: [],
      canceled: false,
      samples: [],
      retrying: false,
      noGzip: !CAN_GZIP,
    };
    buildProgress();
    show("view-progress");
    window.addEventListener("beforeunload", warnLeave);
    // Big files go in chunks. Small ones travel together in packs of up to one
    // chunk's size, so thousands of small files take a handful of requests.
    var queue = [];
    var pack = null;
    files.forEach(function (f) {
      if (f.done) return;
      if (f.size > job.chunk) {
        queue.push({ file: f });
        return;
      }
      if (!pack || pack.size + f.size > job.chunk || pack.files.length >= job.packFiles) {
        pack = { files: [], size: 0 };
        queue.push(pack);
      }
      pack.files.push(f);
      pack.size += f.size;
    });
    var workers = [];
    for (var i = 0; i < Math.min(PARALLEL, queue.length); i++) workers.push(worker(queue));
    job.timer = setInterval(updateProgress, 250);
    Promise.all(workers).then(function () {
      if (!job || job.canceled) return;
      return complete();
    }).catch(function (err) {
      if (!job || job.canceled) return;
      fail(err && err.message ? err.message : MSG.generic);
    });
  }

  function worker(queue) {
    return new Promise(function (resolve, reject) {
      (function next() {
        if (job.canceled) return resolve();
        var task = queue.shift();
        if (!task) return resolve();
        (task.file ? uploadFile(task.file) : uploadPack(task.files)).then(next, reject);
      })();
    });
  }

  function sleep(ms) {
    return new Promise(function (r) { setTimeout(r, ms); });
  }

  // Recent speeds, in bytes per millisecond per stream, kept as running totals
  // that slowly forget old samples. Compressing only pays when the time it
  // saves sending is more than the time it takes.
  var speed = { sendBytes: 0, sendMs: 0, gzipBytes: 0, gzipMs: 0 };

  function note(kind, bytes, ms) {
    speed[kind + "Bytes"] = speed[kind + "Bytes"] * 0.8 + bytes;
    speed[kind + "Ms"] = speed[kind + "Ms"] * 0.8 + Math.max(ms, 1);
  }

  function rate(kind) {
    return speed[kind + "Ms"] ? speed[kind + "Bytes"] / speed[kind + "Ms"] : 0;
  }

  function compress(blob) {
    var t = performance.now();
    return new Response(blob.stream().pipeThrough(new CompressionStream("gzip"))).blob().then(function (b) {
      note("gzip", blob.size, performance.now() - t);
      return b;
    });
  }

  // worthGzip compresses a sample of the blob and says whether it shrank
  // enough to be worth compressing the whole blob. Small blobs are just tried.
  // Once speeds are known, it also weighs the time saved sending against the
  // time spent compressing, so a fast connection skips compression.
  function worthGzip(blob) {
    var send = rate("send"), gz = rate("gzip");
    if (send && gz && gz <= send) return Promise.resolve(false); // can't pay off, even if it shrank to nothing
    if (blob.size <= SAMPLE_SLICES * SAMPLE_SIZE) return Promise.resolve(true);
    var step = (blob.size - SAMPLE_SIZE) / (SAMPLE_SLICES - 1);
    var parts = [];
    for (var i = 0; i < SAMPLE_SLICES; i++) {
      var at = Math.floor(i * step);
      parts.push(blob.slice(at, at + SAMPLE_SIZE));
    }
    var sample = new Blob(parts);
    return compress(sample).then(function (b) {
      var shrink = 1 - b.size / sample.size;
      if (shrink <= 1 - SAMPLE_MAX) return false;
      return !(send && gz) || shrink * gz > send;
    });
  }

  // gzip compresses a blob in the browser if a sample shows it's worth it,
  // and keeps the result only if it's smaller. If anything fails, the blob
  // goes as it is.
  function gzip(blob) {
    var plain = { body: blob, gz: false };
    if (job.noGzip) return Promise.resolve(plain);
    return worthGzip(blob).then(function (worth) {
      if (!worth) return plain;
      return compress(blob).then(function (b) {
        return b.size < blob.size ? { body: b, gz: true } : plain;
      });
    }).catch(function () { return plain; });
  }

  // rejected handles a 400 answer: usually a body damaged on the way, so it's
  // sent again. If compressed requests keep being rejected, something between
  // the browser and server mangles them, so compression is turned off. If plain
  // ones keep being rejected, the upload stops.
  function rejected(state, usedGzip, retry) {
    state.rejected = (state.rejected || 0) + 1;
    if (usedGzip && state.rejected >= 2) {
      job.noGzip = true;
      state.rejected = 0;
    } else if (!usedGzip && state.rejected >= 5) {
      throw new Error(MSG.generic);
    }
    return retry();
  }

  function backoff(attempt) {
    return Math.min(30000, 1000 * Math.pow(2, Math.min(attempt - 1, 5)));
  }

  function uploadFile(f) {
    var url = "/api/uploads/" + job.id + "/" + f.n;
    var attempt = 0;
    var state = {};
    var usedGzip = false;

    function sendChunk() {
      if (job.canceled) return Promise.resolve();
      if (f.sent >= f.size) { f.done = true; return Promise.resolve(); }
      var start = f.sent;
      var end = Math.min(start + job.chunk, f.size);
      return gzip(f.file.slice(start, end)).then(function (out) {
        var headers = { "Upload-Offset": String(start), "Content-Type": "application/offset+octet-stream" };
        usedGzip = out.gz;
        if (out.gz) headers["Content-Encoding"] = "gzip";
        return send("PATCH", url, headers, out.body, function (part) { f.inflight = part * (end - start); });
      }).then(function (r) {
        f.inflight = 0;
        if (r.status === 204) {
          f.sent = Number(r.offset);
          attempt = 0;
          state.rejected = 0;
          setRetrying(false);
          return sendChunk();
        }
        if (r.status === 409 && r.offset != null) {
          f.sent = Number(r.offset);
          return sendChunk();
        }
        if (r.status === 415 && !job.noGzip) {
          job.noGzip = true;
          return sendChunk();
        }
        if (r.status === 404) throw new Error(MSG.gone);
        if (r.status === 507) throw new Error(r.error || MSG.generic);
        if (r.status === 400) return rejected(state, usedGzip, retry);
        if (r.status === 0 || r.status >= 500) return retry();
        throw new Error(r.error || MSG.generic);
      });
    }

    function retry() {
      if (job.canceled) return Promise.resolve();
      setRetrying(true);
      attempt++;
      return sleep(backoff(attempt)).then(function () {
        if (job.canceled) return;
        return fetch(url, { method: "HEAD", cache: "no-store" }).then(function (res) {
          if (res.status === 404) throw new Error(MSG.gone);
          if (!res.ok) return retry();
          f.sent = Number(res.headers.get("Upload-Offset")) || 0;
          return sendChunk();
        }, function () { return retry(); });
      });
    }

    return sendChunk();
  }

  // uploadPack sends small files together. If a pack fails, the page asks
  // which of its files arrived and sends the rest again.
  function uploadPack(files) {
    var url = "/api/uploads/" + job.id + "/pack";
    var attempt = 0;
    var state = {};
    var usedGzip = false;

    function sendPack() {
      if (job.canceled) return Promise.resolve();
      var list = files.filter(function (f) { return !f.done; });
      if (!list.length) return Promise.resolve();
      var form = new FormData();
      list.forEach(function (f) { form.append(String(f.n), f.file, "file"); });
      var req = new Request(url, { method: "POST", body: form });
      var ctype = req.headers.get("Content-Type");
      return req.blob().then(gzip).then(function (out) {
        var headers = { "Content-Type": ctype };
        usedGzip = out.gz;
        if (out.gz) headers["Content-Encoding"] = "gzip";
        return send("POST", url, headers, out.body, function (part) {
          list.forEach(function (f) { f.inflight = part * f.size; });
        });
      }).then(function (r) {
        list.forEach(function (f) { f.inflight = 0; });
        if (r.status === 204) {
          list.forEach(function (f) { f.sent = f.size; f.done = true; });
          attempt = 0;
          state.rejected = 0;
          setRetrying(false);
          return;
        }
        if (r.status === 415 && !job.noGzip) {
          job.noGzip = true;
          return sendPack();
        }
        if (r.status === 404) throw new Error(MSG.gone);
        if (r.status === 507) throw new Error(r.error || MSG.generic);
        if (r.status === 400) return rejected(state, usedGzip, retry);
        if (r.status === 0 || r.status >= 500) return retry();
        throw new Error(r.error || MSG.generic);
      });
    }

    function retry() {
      if (job.canceled) return Promise.resolve();
      setRetrying(true);
      attempt++;
      return sleep(backoff(attempt)).then(function () {
        if (job.canceled) return;
        var list = files.filter(function (f) { return !f.done; });
        return fetch("/api/uploads/" + job.id + "/sizes", {
          method: "POST",
          cache: "no-store",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ files: list.map(function (f) { return f.n; }) }),
        }).then(function (res) {
          if (res.status === 404) throw new Error(MSG.gone);
          if (!res.ok) return retry();
          return res.json().then(function (body) {
            list.forEach(function (f, i) {
              if (body.sizes[i] === f.size) { f.sent = f.size; f.done = true; }
            });
            return sendPack();
          });
        }, function () { return retry(); });
      });
    }

    return sendPack();
  }

  // send makes one request with XMLHttpRequest, which reports upload
  // progress: progress(part) gets the share sent so far, from 0 to 1.
  function send(method, url, headers, body, progress) {
    return new Promise(function (resolve) {
      var xhr = new XMLHttpRequest();
      job.xhrs.push(xhr);
      var forget = function () {
        var i = job.xhrs.indexOf(xhr);
        if (i >= 0) job.xhrs.splice(i, 1);
      };
      var started = performance.now();
      var sentBytes = (body && body.size) || 0;
      xhr.open(method, url);
      Object.keys(headers).forEach(function (k) { xhr.setRequestHeader(k, headers[k]); });
      xhr.upload.onprogress = function (ev) {
        if (ev.lengthComputable && ev.total > 0) progress(ev.loaded / ev.total);
      };
      xhr.onload = function () {
        forget();
        if (xhr.status >= 200 && xhr.status < 300 && sentBytes) note("send", sentBytes, performance.now() - started);
        var body = {};
        try { body = JSON.parse(xhr.responseText || "{}"); } catch (e) {}
        resolve({ status: xhr.status, offset: xhr.getResponseHeader("Upload-Offset"), error: body.error });
      };
      xhr.onerror = xhr.ontimeout = xhr.onabort = function () {
        forget();
        resolve({ status: 0 });
      };
      progress(0);
      xhr.send(body);
    });
  }

  function setRetrying(on) {
    if (!job || job.retrying === on) return;
    job.retrying = on;
    showError($("progress-error"), on ? MSG.connection : "");
  }

  function complete() {
    clearInterval(job.timer);
    updateProgress(true);
    return fetch("/api/uploads/" + job.id + "/complete", { method: "POST" }).then(function (res) {
      return res.json().catch(function () { return {}; }).then(function (body) {
        if (!res.ok) throw new Error(body.error || MSG.generic);
        window.removeEventListener("beforeunload", warnLeave);
        $("progress-heading").textContent = "Upload complete";
        $("cancel").hidden = true;
        $("opening").hidden = false;
        setTimeout(function () { showDone(body); }, 1200);
      });
    });
  }

  function fail(msg) {
    clearInterval(job.timer);
    job.canceled = true;
    job.xhrs.forEach(function (x) { x.abort(); });
    window.removeEventListener("beforeunload", warnLeave);
    fetch("/api/uploads/" + job.id, { method: "DELETE" }).catch(function () {});
    job = null;
    show("view-form");
    resetTurnstile();
    render();
    showError(formError, msg);
  }

  $("cancel").addEventListener("click", function () {
    if (!job) return;
    clearInterval(job.timer);
    job.canceled = true;
    job.xhrs.forEach(function (x) { x.abort(); });
    window.removeEventListener("beforeunload", warnLeave);
    fetch("/api/uploads/" + job.id, { method: "DELETE" }).catch(function () {});
    job = null;
    resetTurnstile();
    show("view-form");
    render();
  });

  function warnLeave(ev) {
    ev.preventDefault();
    ev.returnValue = "";
  }

  // ---------- Progress view ----------

  function buildProgress() {
    var ul = $("progress-list");
    ul.textContent = "";
    job.groups = groupBy(job.files, function (f) { return f.size; });
    job.groups.forEach(function (g) {
      var li = el("li", "p-row");
      var top = el("div", "p-top");
      top.appendChild(badgeFor(g, true));
      top.appendChild(el("span", "p-name", g.name));
      g.detail = el("span", "p-detail", "");
      g.doneNode = el("span", "p-done");
      g.doneNode.appendChild(icon(CHECK, 14, 2.5));
      g.doneNode.appendChild(document.createTextNode("Done"));
      g.doneNode.hidden = true;
      top.appendChild(g.detail);
      top.appendChild(g.doneNode);
      var bar = el("div", "p-bar");
      g.fill = el("div", "p-bar-fill");
      bar.appendChild(g.fill);
      li.appendChild(top);
      li.appendChild(bar);
      g.li = li;
      ul.appendChild(li);
    });
    $("progress-heading").textContent = "Uploading " + plural(job.files.length, "file", "files");
    $("cancel").hidden = false;
    $("opening").hidden = true;
    showError($("progress-error"), "");
  }

  function updateProgress(final) {
    if (!job) return;
    var sent = 0;
    job.files.forEach(function (f) { sent += Math.min(f.size, f.sent + (f.done ? 0 : f.inflight || 0)); });
    if (final) sent = job.total;
    var now = Date.now();
    job.samples.push({ t: now, b: sent });
    while (job.samples.length > 2 && now - job.samples[0].t > 8000) job.samples.shift();
    var first = job.samples[0];
    var speed = now > first.t ? (sent - first.b) / ((now - first.t) / 1000) : 0;

    var pct = job.total > 0 ? Math.floor(sent / job.total * 100) : 100;
    if (!final && pct >= 100) pct = 99;
    $("pct").textContent = pct + "%";
    $("bar-fill").style.width = pct + "%";
    $("bar").setAttribute("aria-valuenow", String(pct));
    if (final) {
      $("status").textContent = formatSize(job.total) + " sent";
    } else {
      var parts = [formatSize(sent) + " of " + formatSize(job.total)];
      if (speed > 0) {
        parts.push(formatSpeed(speed));
        var left = formatLeft((job.total - sent) / speed);
        if (left) parts.push(left);
      }
      $("status").textContent = parts.join(" · ");
    }

    job.groups.forEach(function (g) {
      var gSent = 0, gDone = 0;
      g.files.forEach(function (f) {
        var s = final || f.done ? f.size : Math.min(f.size, f.sent + (f.inflight || 0));
        gSent += s;
        if (final || f.done) gDone++;
      });
      var done = gDone === g.files.length;
      var p = g.size > 0 ? gSent / g.size * 100 : (done ? 100 : 0);
      g.fill.style.width = p.toFixed(1) + "%";
      g.li.classList.toggle("complete", done);
      g.doneNode.hidden = !done;
      g.detail.hidden = done;
      if (!done) {
        g.detail.textContent = g.folder || g.loose
          ? gDone.toLocaleString("en-US") + " / " + plural(g.files.length, "file", "files")
          : formatSize(gSent) + " / " + formatSize(g.size);
      }
    });
  }

  // ---------- Link ready ----------

  function show(id) {
    ["view-form", "view-progress", "view-done"].forEach(function (v) { $(v).hidden = v !== id; });
    window.scrollTo(0, 0);
  }

  function showDone(body) {
    job = null;
    $("done-files").textContent = body.files;
    $("done-expires").textContent = body.expires;
    // With PUBLIC_LINKS off there is no link: only the team gets it.
    if (body.url && $("share-link")) {
      $("share-link").value = body.url;
      $("open-share").href = body.url;
      $("done-limit").textContent = body.limit;
      $("qr").src = "/d/" + encodeURIComponent(body.id) + "/qr.svg";
    }
    show("view-done");
    ($("copy") || $("send-more")).focus();
  }

  if ($("copy")) $("copy").addEventListener("click", function () {
    var input = $("share-link");
    var done = function () {
      $("copy-label").textContent = "Copied";
      $("copy").classList.add("copied");
      setTimeout(function () {
        $("copy-label").textContent = "Copy";
        $("copy").classList.remove("copied");
      }, 2000);
    };
    if (navigator.clipboard && window.isSecureContext) {
      navigator.clipboard.writeText(input.value).then(done, function () {
        input.select();
        document.execCommand("copy");
        done();
      });
    } else {
      input.select();
      document.execCommand("copy");
      done();
    }
  });

  if ($("share-link")) $("share-link").addEventListener("focus", function () { this.select(); });

  // Start over in place, so a password from the link is kept.
  $("send-more").addEventListener("click", function () {
    entries = [];
    resetTurnstile();
    render();
    show("view-form");
  });

  render();
})();
