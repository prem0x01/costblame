// costblame UI behaviour. Pages work without any of it.

// A row or suspect that was just reviewed flashes once, so the eye finds it.
(function () {
  "use strict";
  document.addEventListener("htmx:afterSwap", function (evt) {
    var path = evt.detail && evt.detail.requestConfig && evt.detail.requestConfig.path;
    if (!path || !/\/(confirm|dismiss)$/.test(path)) return;
    var el = document.getElementById(evt.detail.target.id);
    if (!el) return;
    el.classList.add("just-settled");
    window.setTimeout(function () { el.classList.remove("just-settled"); }, 900);
  });
})();

// Copy buttons: <button data-copy="#selector"> copies that input's value or
// that block's text.
// navigator.clipboard only exists on HTTPS and localhost, so fall back to
// selecting the text and execCommand for plain-HTTP installs.
(function () {
  "use strict";
  document.addEventListener("click", function (ev) {
    var btn = ev.target.closest && ev.target.closest("[data-copy]");
    if (!btn) return;
    var src = document.querySelector(btn.getAttribute("data-copy"));
    if (!src) return;
    var text = "value" in src ? src.value : src.textContent;
    var done = function () {
      btn.textContent = "Copied";
      setTimeout(function () { btn.textContent = "Copy"; }, 1500);
    };
    var fallback = function () {
      if (src.select) {
        src.focus();
        src.select();
      } else {
        window.getSelection().selectAllChildren(src);
      }
      try { if (document.execCommand("copy")) done(); } catch (e) { /* the text stays selected for a manual copy */ }
    };
    if (navigator.clipboard && window.isSecureContext) {
      navigator.clipboard.writeText(text).then(done, fallback);
    } else {
      fallback();
    }
  });
})();

// Chart tooltips: anything with data-tip shows it beside the pointer.
(function () {
  "use strict";
  var tip = null;
  function hide() { if (tip) { tip.remove(); tip = null; } }
  document.addEventListener("pointermove", function (ev) {
    var el = ev.target.closest && ev.target.closest("[data-tip]");
    if (!el) { hide(); return; }
    if (!tip || !tip.isConnected) {
      tip = document.createElement("div");
      tip.className = "tip";
      document.body.appendChild(tip);
    }
    tip.textContent = el.getAttribute("data-tip");
    var w = tip.offsetWidth;
    tip.style.left = Math.max(8, Math.min(ev.clientX + 14, window.innerWidth - w - 8)) + "px";
    tip.style.top = Math.max(8, ev.clientY - tip.offsetHeight - 10) + "px";
  });
  document.addEventListener("pointerleave", hide);
})();

// Forms that make a live call (testing AWS, Slack, an AI provider) can take a
// few seconds: show that something is happening and stop double submits.
(function () {
  "use strict";
  document.addEventListener("submit", function (ev) {
    var form = ev.target;
    var msg = form.getAttribute && form.getAttribute("data-busy");
    if (!msg) return;
    var btn = form.querySelector("button[type=submit]");
    if (!btn) return;
    // Disable after the browser has collected the form, so nothing is lost.
    setTimeout(function () { btn.disabled = true; btn.textContent = msg; }, 0);
  });
})();
