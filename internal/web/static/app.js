// costblame UI behaviour. Pages work without any of it.

// Moving between pages. htmx animates every swap as a view transition; that is
// right for opening a page and for a verdict, and wrong for a part of the page
// that quietly refreshes itself.
(function () {
  "use strict";
  var root = document.documentElement, timer;
  function isPage(evt) { return evt.detail && evt.detail.target === document.body; }
  function isVerdict(evt) {
    var c = evt.detail && evt.detail.requestConfig;
    return !!c && /\/(confirm|dismiss)$/.test(c.path);
  }
  document.addEventListener("htmx:beforeTransition", function (evt) {
    if (!isPage(evt) && !isVerdict(evt)) evt.preventDefault();
  });
  document.addEventListener("htmx:beforeRequest", function (evt) {
    if (isPage(evt)) root.classList.add("loading");
  });
  document.addEventListener("htmx:afterRequest", function () { root.classList.remove("loading"); });
  document.addEventListener("htmx:beforeSwap", function (evt) {
    if (!isPage(evt)) return;
    window.clearTimeout(timer);
    root.classList.add("enter");
    timer = window.setTimeout(function () { root.classList.remove("enter"); }, 2600);
  });
  // A row or suspect that was just reviewed flashes once, so the eye finds it.
  document.addEventListener("htmx:afterSwap", function (evt) {
    if (!isVerdict(evt)) return;
    var el = document.getElementById(evt.detail.target.id);
    if (!el) return;
    el.classList.add("just-settled");
    window.setTimeout(function () { el.classList.remove("just-settled"); }, 1400);
    if (el.classList.contains("suspect")) el.focus({ preventScroll: true });
  });
})();

// The headline figure rolls into place digit by digit: on opening the page, and
// again if a refresh brings a different figure.
(function () {
  "use strict";
  var seen = {}, still = window.matchMedia("(prefers-reduced-motion: reduce)");
  function roll(el, from, to) {
    el.textContent = "";
    el.setAttribute("aria-label", to);
    to.split("").forEach(function (c, i) {
      var cell = document.createElement("span");
      cell.setAttribute("aria-hidden", "true");
      if (!/\d/.test(c)) { cell.textContent = c; el.appendChild(cell); return; }
      cell.className = "digit";
      var strip = document.createElement("span"), a = /\d/.test(from[i] || "") ? +from[i] : 0, n = +c;
      var steps = ((n - a + 10) % 10) + 10;
      for (var k = 0; k <= steps; k++) { var d = document.createElement("i"); d.textContent = (a + k) % 10; strip.appendChild(d); }
      cell.appendChild(strip); el.appendChild(cell);
      strip.animate([{ transform: "translateY(0)" }, { transform: "translateY(" + (-100 * steps / (steps + 1)) + "%)" }],
        { duration: 1100 + i * 160, easing: "cubic-bezier(.16,1,.3,1)", fill: "forwards" });
    });
    window.setTimeout(function () { if (el.isConnected) { el.textContent = to; el.removeAttribute("aria-label"); } }, 1100 + to.length * 160 + 80);
  }
  function scan(opened) {
    document.querySelectorAll("[data-roll]").forEach(function (el) {
      var key = location.pathname + el.dataset.roll, to = el.textContent.trim(), from = seen[key];
      if (el.firstElementChild || from === to && !opened) return;
      seen[key] = to;
      if (!still.matches && (opened || from)) roll(el, opened ? "" : from, to);
    });
  }
  scan(true);
  document.addEventListener("htmx:afterSettle", function (evt) { scan(evt.detail.target === document.body); });
})();

// Reading a plot: a line follows the pointer (or the arrow keys) and the
// figures beside it change to that day's.
(function () {
  "use strict";
  var cur = null;
  function data(box) { return box.scrub || (box.scrub = JSON.parse(box.dataset.scrub)); }
  function show(box, i) {
    var s = data(box), plot = box.querySelector(".f-plot, .cc-plot"), line = plot.querySelector(".scrub");
    i = Math.max(0, Math.min(s.x.length - 1, i));
    if (!line) {
      line = document.createElement("div"); line.className = "scrub";
      line.appendChild(document.createElement("span")); line.appendChild(document.createElement("i"));
      plot.appendChild(line);
    }
    if (cur && cur.box === box && cur.i === i) return;
    clear(box);
    cur = { box: box, i: i };
    box.classList.add("scrubbing");
    line.style.left = s.x[i] + "%";
    line.classList.toggle("flip", s.x[i] > 80);
    line.firstChild.textContent = s.y ? s.d[i] + "  " + s.r[0][i] : s.d[i];
    if (s.y) { line.lastChild.style.top = s.y[i] + "%"; return; }
    box.querySelectorAll(".f-read").forEach(function (el) {
      if (!el.keep) el.keep = [el.children[0].textContent, el.children[1].textContent];
      el.children[0].textContent = s.r[el.dataset.row][i];
      el.children[1].textContent = "";
    });
  }
  function clear(but) {
    if (!cur || cur.box === but) return;
    var box = cur.box; cur = null;
    box.classList.remove("scrubbing");
    box.querySelectorAll(".f-read").forEach(function (el) {
      if (el.keep) { el.children[0].textContent = el.keep[0]; el.children[1].textContent = el.keep[1]; }
    });
  }
  document.addEventListener("pointermove", function (ev) {
    var plot = ev.target.closest && ev.target.closest(".f-plot, .cc-plot");
    if (!plot) { if (cur && !cur.keys) clear(); return; }
    var box = plot.closest("[data-scrub]"), r = plot.getBoundingClientRect(), at = (ev.clientX - r.left) / r.width * 100;
    var x = data(box).x, best = 0;
    for (var i = 1; i < x.length; i++) if (Math.abs(x[i] - at) < Math.abs(x[best] - at)) best = i;
    show(box, best);
  }, { passive: true });
  document.addEventListener("keydown", function (ev) {
    var box = ev.target;
    if (!box.matches || !box.matches(".field") || (ev.key !== "ArrowLeft" && ev.key !== "ArrowRight")) return;
    ev.preventDefault();
    var n = data(box).x.length, i = cur && cur.box === box ? cur.i + (ev.key === "ArrowRight" ? 1 : -1) : n - 1;
    show(box, i); cur.keys = true;
  });
  document.addEventListener("focusout", function (ev) { if (cur && cur.box === ev.target) clear(); });
})();

// Pointing at one thing lights up the same thing elsewhere: a service in the
// table and its line, a suspect and its mark on the chart, a check and its arc.
(function () {
  "use strict";
  var on = [];
  function off() { on.forEach(function (el) { el.classList.remove("lit", "has-lit"); }); on = []; }
  function lit(scope, els) {
    if (!scope || !els.length) return;
    scope.classList.add("has-lit"); on.push(scope);
    els.forEach(function (el) { el.classList.add("lit"); on.push(el); });
  }
  function all(scope, sel) { return scope ? Array.prototype.slice.call(scope.querySelectorAll(sel)) : []; }
  document.addEventListener("pointerover", function (ev) {
    var t = ev.target;
    if (!t.closest) return;
    off();
    var field = document.querySelector(".field"), chart = document.querySelector(".cost-chart"), el;
    if ((el = t.closest("[data-service]")) && field) {
      var name = all(field, ".f-name").filter(function (n) { return n.title === el.dataset.service; })[0];
      if (name) lit(field, all(field, '[data-row="' + name.dataset.row + '"]'));
    } else if ((el = t.closest(".field [data-row]"))) {
      lit(field, all(field, '[data-row="' + el.dataset.row + '"]'));
    }
    if ((el = t.closest("[data-pin]"))) {
      var same = '[data-pin="' + el.dataset.pin + '"]';
      lit(chart, all(chart, same));
      if (chart && chart.contains(el)) { var list = document.querySelector(".suspects"); lit(list, all(list, same)); }
    }
    if ((el = t.closest("[data-arc]"))) {
      var card = el.closest(".suspect, .score-panel");
      lit(card, all(card, ".ring-arc.a" + el.dataset.arc));
    }
  });
})();

// Suspects from the keyboard. C and X only act on the suspect that has focus,
// so a stray key press elsewhere can't record a verdict.
(function () {
  "use strict";
  document.addEventListener("keydown", function (ev) {
    if (ev.ctrlKey || ev.metaKey || ev.altKey || /^(INPUT|SELECT|TEXTAREA)$/.test(ev.target.tagName) || document.querySelector("dialog[open]")) return;
    var cards = Array.prototype.slice.call(document.querySelectorAll(".suspects > .suspect"));
    if (!cards.length) return;
    var k = ev.key.toLowerCase(), i = cards.indexOf(ev.target);
    if (k === "j" || k === "k") {
      i = i < 0 ? 0 : Math.max(0, Math.min(cards.length - 1, i + (k === "j" ? 1 : -1)));
      cards[i].focus({ preventScroll: true });
      cards[i].scrollIntoView({ block: "center", behavior: "smooth" });
    } else if (i >= 0 && !ev.repeat && (k === "c" || k === "x")) {
      var btn = cards[i].querySelector(k === "c" ? '[hx-post$="/confirm"]' : '[hx-post$="/dismiss"]');
      if (btn) btn.click();
    } else if (i >= 0 && !ev.repeat && k === "o") {
      var change = cards[i].querySelector(".change-link");
      if (change) change.click();
    }
  });
  // The whole row opens what its first link opens.
  document.addEventListener("click", function (ev) {
    var row = ev.target.closest && ev.target.closest("tr.row-link");
    if (!row || ev.target.closest("a, button, input") || String(window.getSelection())) return;
    var a = row.querySelector("a");
    if (a) a.click();
  });
})();

// Light and dark. The new theme spreads out from the switch.
(function () {
  "use strict";
  var root = document.documentElement;
  document.addEventListener("click", function (ev) {
    var btn = ev.target.closest && ev.target.closest("[data-theme-toggle]");
    if (!btn) return;
    var next = root.dataset.theme === "light" ? "dark" : "light";
    function set() {
      root.dataset.theme = next;
      try { localStorage.setItem("theme", next); } catch (e) { /* storage is off: lasts until the page is reloaded */ }
    }
    if (!document.startViewTransition || window.matchMedia("(prefers-reduced-motion: reduce)").matches) { set(); return; }
    var r = btn.getBoundingClientRect(), x = r.left + 28, y = r.top + r.height / 2;
    root.style.setProperty("--tx", x + "px"); root.style.setProperty("--ty", y + "px");
    root.style.setProperty("--tr", Math.hypot(Math.max(x, innerWidth - x), Math.max(y, innerHeight - y)) + "px");
    root.classList.add("theming");
    var done = function () { root.classList.remove("theming"); };
    document.startViewTransition(set).finished.then(done, done);
  });
})();

// The command menu: every page, plus recent spikes and suspects, by name.
(function () {
  "use strict";
  var items = null, shown = [], at = 0;
  function dlg() { return document.getElementById("jump"); }
  function pages() {
    return Array.prototype.map.call(document.querySelectorAll(".sidebar nav a, a.side-link, a.user-who"), function (a) {
      var label = a.querySelector("span");
      return { group: "Pages", title: a.classList.contains("user-who") ? "Your account" : (label || a).textContent.trim(), sub: "", url: a.getAttribute("href") };
    }).concat([{ group: "Pages", title: document.documentElement.dataset.theme === "light" ? "Switch to the dark theme" : "Switch to the light theme", sub: "", theme: true }]);
  }
  // Every word typed must appear; matches at the start of a word come first.
  function score(it, words) {
    var hay = (it.title + " " + it.sub).toLowerCase(), s = 0;
    for (var i = 0; i < words.length; i++) {
      var p = hay.indexOf(words[i]);
      if (p < 0) return -1;
      s += p === 0 ? 3 : /[\s@#\/-]/.test(hay[p - 1]) ? 2 : 1;
    }
    return s;
  }
  function draw() {
    var d = dlg(), list = d.querySelector("#jump-list"), words = d.querySelector("input").value.toLowerCase().split(/\s+/).filter(Boolean);
    var per = words.length ? 6 : 4, count = {};
    shown = pages().concat(items || []).map(function (it) { return { it: it, s: score(it, words) }; })
      .filter(function (r) { return r.s >= 0; });
    if (words.length) shown.sort(function (a, b) { return b.s - a.s; });
    var order = ["Pages", "Spikes", "Services", "Suspects"];
    if (words.length && shown[0]) order.sort(function (a, b) { return (b === shown[0].it.group) - (a === shown[0].it.group); });
    shown = shown.filter(function (r) { return (count[r.it.group] = (count[r.it.group] || 0) + 1) <= (r.it.group === "Pages" && !words.length ? 12 : per); }).map(function (r) { return r.it; });
    shown.sort(function (a, b) { return order.indexOf(a.group) - order.indexOf(b.group); });
    at = Math.max(0, Math.min(at, shown.length - 1));
    list.textContent = "";
    var group = "";
    shown.forEach(function (it, i) {
      if (it.group !== group) {
        group = it.group;
        var g = document.createElement("div"); g.className = "jump-group"; g.setAttribute("role", "presentation"); g.textContent = group; list.appendChild(g);
      }
      var row = document.createElement("div");
      row.className = "jump-item"; row.id = "jump-" + i; row.setAttribute("role", "option"); row.dataset.i = i;
      var b = document.createElement("b"), sm = document.createElement("small");
      b.textContent = it.title; sm.textContent = it.sub; row.appendChild(b); row.appendChild(sm);
      list.appendChild(row);
    });
    if (!shown.length) { var p = document.createElement("p"); p.className = "jump-none"; p.textContent = items ? "Nothing matches that." : "Loading"; list.appendChild(p); }
    pick(at, true);
  }
  function pick(i, scroll) {
    at = i;
    dlg().querySelectorAll(".jump-item").forEach(function (el, k) {
      el.setAttribute("aria-selected", k === at);
      if (k === at && scroll) el.scrollIntoView({ block: "nearest" });
    });
    var input = dlg().querySelector("input");
    if (shown.length) input.setAttribute("aria-activedescendant", "jump-" + at); else input.removeAttribute("aria-activedescendant");
  }
  function open() {
    var d = dlg();
    if (!d || d.open) return;
    items = null; at = 0; d.querySelector("input").value = "";
    d.showModal(); draw();
    fetch(d.dataset.src, { headers: { Accept: "application/json" } })
      .then(function (r) { return r.ok ? r.json() : []; })
      .catch(function () { return []; })
      .then(function (list) { items = list; if (d.open) draw(); });
  }
  function go() {
    var it = shown[at];
    if (!it) return;
    dlg().close();
    if (it.theme) { document.querySelector("[data-theme-toggle]").click(); return; }
    // Through a link, so it is a normal boosted page change.
    var a = document.createElement("a"); a.href = it.url; a.hidden = true; document.querySelector(".sidebar").appendChild(a);
    window.htmx.process(a); a.click();
  }
  document.addEventListener("keydown", function (ev) {
    if ((ev.ctrlKey || ev.metaKey) && ev.key.toLowerCase() === "k") { ev.preventDefault(); if (dlg() && dlg().open) dlg().close(); else open(); return; }
    if (!ev.target.closest || !ev.target.closest("#jump")) return;
    if (ev.key === "ArrowDown" || ev.key === "ArrowUp") { ev.preventDefault(); if (shown.length) pick((at + (ev.key === "ArrowDown" ? 1 : shown.length - 1)) % shown.length, true); }
    else if (ev.key === "Enter") { ev.preventDefault(); go(); }
  });
  document.addEventListener("input", function (ev) { if (ev.target.id === "jump-input") { at = 0; draw(); } });
  document.addEventListener("pointermove", function (ev) {
    var row = ev.target.closest && ev.target.closest(".jump-item");
    if (row && +row.dataset.i !== at) pick(+row.dataset.i, false);
  });
  document.addEventListener("click", function (ev) {
    if (!ev.target.closest) return;
    if (ev.target.closest("[data-jump]")) open();
    else if (ev.target.closest(".jump-item")) go();
    else if (ev.target.id === "jump") ev.target.close(); // the backdrop
  });
  if (/Mac|iP/.test(navigator.platform)) {
    var mac = function () { document.querySelectorAll(".jump-open kbd").forEach(function (k) { k.textContent = "\u2318K"; }); };
    mac(); document.addEventListener("htmx:afterSettle", mac);
  }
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
