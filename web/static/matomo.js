// Matomo tracking, loaded only when MATOMO_URL and MATOMO_SITE_ID are set.
// Page addresses are sent with share IDs masked as /d/[share].
(function () {
  "use strict";
  var me = document.currentScript;
  var base = me.dataset.url;
  var site = me.dataset.site;
  var path = me.dataset.path || "/";
  var _paq = (window._paq = window._paq || []);
  _paq.push(["setTrackerUrl", base + "matomo.php"]);
  _paq.push(["setSiteId", site]);
  _paq.push(["setCustomUrl", location.origin + path]);
  _paq.push(["setReferrerUrl", ""]);
  _paq.push(["trackPageView"]);

  window.dropoffTrackDownload = function (maskedPath) {
    _paq.push(["trackLink", location.origin + maskedPath, "download"]);
  };

  var g = document.createElement("script");
  g.async = true;
  g.src = base + "matomo.js";
  document.head.appendChild(g);
})();
