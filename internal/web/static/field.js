// The live field behind the sign-in and first-run pages: cost lines that rise
// and heat up near the pointer. With data-live="spikes", a commit lands on a
// line now and then and the cost steps up after it, which is the product in one
// picture. It is decoration, shows no figures, and is hidden from assistive
// technology.
(function () {
  "use strict";
  var still = window.matchMedia("(prefers-reduced-motion: reduce)");
  var GAP = 34, AMP = 120;

  function ease(t) { return t <= 0 ? 0 : t >= 1 ? 1 : 1 - Math.pow(1 - t, 3); }
  // A step that lands with one small overshoot.
  function land(t) { return t <= 0 ? 0 : 1 - Math.exp(-6 * t) * Math.cos(9 * t); }

  function start(canvas) {
    if (canvas.fieldOn) return;
    canvas.fieldOn = true;
    var ctx = canvas.getContext("2d");
    var spikes = canvas.dataset.live === "spikes";
    var w = 0, h = 0, rows = [], pal = {}, events = [], next = 900;
    var ptr = { x: 0, y: 0, tx: 0, ty: 0, on: 0, want: 0 };
    var t0 = performance.now();

    function theme() {
      var cs = getComputedStyle(document.documentElement);
      ["bg", "cold-dim", "cold", "heat-1", "heat-2", "hot"].forEach(function (k) { pal[k] = cs.getPropertyValue("--" + k).trim(); });
    }
    function size() {
      var r = canvas.getBoundingClientRect(), d = Math.min(window.devicePixelRatio || 1, 2);
      w = r.width; h = r.height;
      canvas.width = Math.round(w * d); canvas.height = Math.round(h * d);
      ctx.setTransform(d, 0, 0, d, 0, 0);
      rows = [];
      for (var y = GAP * 2, i = 0; y < h + GAP; y += GAP, i++) rows.push({ y: y, p: i * 1.7, s: 0.6 + (i * 37 % 10) / 12 });
    }
    function heightAt(row, i, x, t) {
      var v = 3.5 * Math.sin(x / 70 * row.s + row.p + t * 0.5) + 2.5 * Math.sin(x / 31 + row.p * 3 - t * 0.35);
      if (ptr.on > 0.01) {
        var dx = (x - ptr.x) / 95, dy = (row.y - 30 - ptr.y) / 60;
        v += AMP * 0.8 * ptr.on * Math.exp(-dx * dx - dy * dy);
      }
      for (var k = 0; k < events.length; k++) {
        var e = events[k];
        if (e.row !== i) continue;
        var side = 1 / (1 + Math.exp(-(x - e.x) / 7));
        v += e.size * side * land(t - e.t - 0.55) * (1 - ease((t - e.t - 6) / 2));
      }
      return v;
    }
    function draw(now) {
      var t = (now - t0) / 1000, reveal = still.matches ? 1 : ease(t / 1.6);
      ptr.x += (ptr.tx - ptr.x) * 0.12; ptr.y += (ptr.ty - ptr.y) * 0.12; ptr.on += (ptr.want - ptr.on) * 0.08;
      ctx.clearRect(0, 0, w, h);
      for (var i = 0; i < rows.length; i++) {
        var row = rows[i], end = w * Math.min(1, reveal * 1.35 - 0.35 * i / rows.length), top = 0, x, v;
        if (end <= 0) continue;
        ctx.beginPath();
        for (x = -10; x <= end + 6; x += 6) { v = heightAt(row, i, x, t); top = Math.max(top, v); ctx.lineTo(x, row.y - v); }
        var g = ctx.createLinearGradient(0, row.y, 0, row.y - AMP);
        g.addColorStop(0, pal["cold-dim"]); g.addColorStop(0.12, pal.cold); g.addColorStop(0.42, pal["heat-1"]); g.addColorStop(0.7, pal["heat-2"]); g.addColorStop(1, pal.hot);
        ctx.save();
        ctx.lineTo(x, row.y + GAP); ctx.lineTo(-10, row.y + GAP); ctx.fillStyle = pal.bg; ctx.fill();
        ctx.restore();
        ctx.beginPath();
        for (x = -10; x <= end + 6; x += 6) ctx.lineTo(x, row.y - heightAt(row, i, x, t));
        ctx.strokeStyle = g; ctx.lineWidth = 1.5 + Math.min(1.2, top / 90); ctx.lineJoin = "round"; ctx.stroke();
      }
      events.forEach(function (e) {
        var row = rows[e.row], a = t - e.t;
        if (!row) return;
        var fall = ease(a / 0.5), y = row.y - 90 * (1 - fall) - heightAt(row, e.row, e.x, t) * fall;
        ctx.globalAlpha = Math.min(1, a * 4) * (1 - ease((a - 6) / 1.5));
        ctx.beginPath(); ctx.arc(e.x, y, 7, 0, 7); ctx.fillStyle = pal.bg; ctx.fill();
        ctx.lineWidth = 4; ctx.strokeStyle = pal.hot; ctx.stroke();
        if (a > 0.5 && a < 1.5) { ctx.globalAlpha *= 1.5 - a; ctx.lineWidth = 1.5; ctx.beginPath(); ctx.arc(e.x, y, 7 + 46 * ease(a - 0.5), 0, 7); ctx.stroke(); }
        ctx.globalAlpha = 1;
      });
      events = events.filter(function (e) { return t - e.t < 8; });
      if (spikes && !still.matches && now - t0 > next) {
        next = now - t0 + 2300 + Math.random() * 1400;
        events.push({ row: 4 + Math.floor(Math.random() * Math.max(1, rows.length - 6)), x: w * (0.12 + Math.random() * 0.6), size: 50 + Math.random() * 50, t: t });
      }
    }
    function frame(now) {
      if (!canvas.isConnected) { ro.disconnect(); mo.disconnect(); window.removeEventListener("pointermove", move); return; }
      draw(now);
      if (!still.matches) requestAnimationFrame(frame);
    }
    function move(ev) {
      var r = canvas.getBoundingClientRect();
      ptr.tx = ev.clientX - r.left; ptr.ty = ev.clientY - r.top;
      ptr.want = ptr.tx > 0 && ptr.tx < r.width && ptr.ty > 0 && ptr.ty < r.height + 20 ? 1 : 0;
      if (ptr.on < 0.02) { ptr.x = ptr.tx; ptr.y = ptr.ty; }
    }
    var ro = new ResizeObserver(function () { size(); if (still.matches) draw(performance.now()); });
    var mo = new MutationObserver(function () { theme(); if (still.matches) draw(performance.now()); });
    theme(); size(); ro.observe(canvas);
    mo.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme"] });
    window.addEventListener("pointermove", move, { passive: true });
    requestAnimationFrame(frame);
  }
  function scan() { document.querySelectorAll("canvas.live-field").forEach(start); }
  scan();
  document.addEventListener("htmx:afterSettle", scan);
})();
