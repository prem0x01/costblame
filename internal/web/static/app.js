// costblame UI behavior: count-up animation for real server-rendered numbers
// and a settle flash after htmx swaps. No data originates here — every
// number animated is read from a data-countup attribute the server already
// filled in with a real query result.
(function () {
  "use strict";

  function runCountUps(root) {
    var scope = root && root.querySelectorAll ? root : document;
    var els = scope.querySelectorAll("[data-countup]");
    for (var i = 0; i < els.length; i++) {
      animateOne(els[i]);
    }
  }

  function animateOne(el) {
    var target = parseInt(el.getAttribute("data-countup"), 10);
    if (isNaN(target)) return;
    if (el.getAttribute("data-countup-done") === String(target)) return;
    el.setAttribute("data-countup-done", String(target));

    var duration = 650;
    var start = null;

    function tick(ts) {
      if (start === null) start = ts;
      var p = Math.min((ts - start) / duration, 1);
      var eased = 1 - Math.pow(1 - p, 3); // ease-out-cubic
      el.textContent = String(Math.round(target * eased));
      if (p < 1) {
        window.requestAnimationFrame(tick);
      } else {
        el.textContent = String(target);
      }
    }
    window.requestAnimationFrame(tick);
  }

  function flashSettled(target) {
    if (!target || !target.classList) return;
    target.classList.add("just-settled");
    window.setTimeout(function () {
      target.classList.remove("just-settled");
    }, 900);
  }

  function staggerRows(root) {
    var scope = root && root.querySelectorAll ? root : document;
    var rows = scope.querySelectorAll("table tbody tr:not([data-staggered])");
    for (var i = 0; i < rows.length; i++) {
      var row = rows[i];
      row.setAttribute("data-staggered", "1");
      row.style.animationDelay = Math.min(i * 35, 350) + "ms";
      row.classList.add("row-enter");
    }
  }

  document.addEventListener("DOMContentLoaded", function () {
    runCountUps(document);
    staggerRows(document);
  });

  document.body.addEventListener("htmx:afterSettle", function (evt) {
    runCountUps(evt.target);
    staggerRows(evt.target);
    flashSettled(evt.detail && evt.detail.target);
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
