// Dropoff download page: open folders, show more files, record downloads in Matomo.
(function () {
  "use strict";

  document.querySelectorAll(".folder-toggle").forEach(function (btn) {
    btn.addEventListener("click", function () {
      var open = btn.getAttribute("aria-expanded") !== "true";
      btn.setAttribute("aria-expanded", String(open));
      var files = btn.closest(".row-folder").querySelector(".folder-files");
      if (files) files.hidden = !open;
    });
  });

  // "Show more" in a folder loads its next files from the server.
  var rows = document.getElementById("rows");
  document.querySelectorAll(".load-more").forEach(function (btn) {
    btn.addEventListener("click", function () {
      if (btn.disabled) return;
      btn.disabled = true;
      var url = rows.dataset.list + "?folder=" + encodeURIComponent(btn.dataset.folder) + "&from=" + encodeURIComponent(btn.dataset.from);
      fetch(url, { cache: "no-store" }).then(function (res) {
        if (!res.ok) throw new Error("list failed");
        return res.json();
      }).then(function (body) {
        var more = btn.closest("li");
        var icon = document.querySelector(".btn-all svg");
        body.rows.forEach(function (r) {
          var li = document.createElement("li");
          var name = document.createElement("span");
          name.className = "sub-name";
          name.textContent = r.name;
          var size = document.createElement("span");
          size.className = "sub-size mono";
          size.textContent = r.size;
          var a = document.createElement("a");
          a.href = r.url;
          a.className = "icon-btn icon-btn-quiet";
          a.setAttribute("data-track", "/f");
          a.setAttribute("aria-label", "Download " + r.name);
          if (icon) a.appendChild(icon.cloneNode(true));
          li.appendChild(name);
          li.appendChild(size);
          li.appendChild(a);
          more.parentNode.insertBefore(li, more);
        });
        if (body.left > 0) {
          btn.dataset.from = String(body.next);
          btn.textContent = body.more;
          btn.disabled = false;
        } else {
          more.remove();
        }
      }).catch(function () {
        btn.disabled = false;
        btn.textContent = "Couldn't load more files. Try again";
      });
    });
  });

  document.querySelectorAll(".show-more").forEach(function (btn) {
    btn.addEventListener("click", function () {
      var ul = btn.closest("ul");
      Array.prototype.forEach.call(ul.children, function (li) {
        if (li.hasAttribute("data-more")) li.hidden = false;
      });
      btn.closest("li").remove();
    });
  });

  // Downloads are sent to Matomo with the share ID masked as [share].
  document.addEventListener("click", function (ev) {
    var a = ev.target.closest && ev.target.closest("a[data-track]");
    if (!a || !window.dropoffTrackDownload) return;
    var path = new URL(a.href, location.href).pathname.replace(/^\/d\/[^/]+/, "/d/[share]");
    window.dropoffTrackDownload(path);
  });
})();
