// Language is the page's when its path names one (/es/), so a shared link
// opens in the language it was shared in. Elsewhere it is the visitor's: ?lang=
// first, then a choice they made here, then the browser's own list. English
// ships inline; any other dictionary loads before the page shows, and a
// dictionary that never arrives shows English.
(function () {
  var d = document.documentElement, have = ["en", "es", "pt", "fr", "de", "ja", "zh"], tags = { pt: "pt-BR", zh: "zh-Hans" };
  function pick() {
    var p = location.pathname.split("/")[1];
    if (p && have.indexOf(p) >= 0) return p;
    var q = new URLSearchParams(location.search).get("lang");
    if (q && have.indexOf(q) >= 0) return q;
    try { var s = localStorage.getItem("factor-lang"); if (s && have.indexOf(s) >= 0) return s; } catch (e) {}
    var list = navigator.languages || [navigator.language || "en"];
    for (var i = 0; i < list.length; i++) {
      var base = String(list[i] || "").toLowerCase().split("-")[0];
      if (have.indexOf(base) >= 0) return base;
    }
    return "en";
  }
  var lang = pick();
  d.lang = tags[lang] || lang;
  d.setAttribute("data-lang", lang);
  if (!matchMedia("(prefers-reduced-motion: reduce)").matches) d.classList.add("pending");
  setTimeout(function () { d.classList.remove("pending", "i18n-wait"); }, 3000);
  window.__i18n = new Promise(function (done) {
    if (lang === "en") return done(null);
    d.classList.add("i18n-wait");
    var s = document.createElement("script");
    s.src = "/i18n/" + lang + ".js";
    s.onload = function () { done(window.FACTOR_DICT || null); };
    s.onerror = function () { done(null); };
    document.head.appendChild(s);
  });
})();
