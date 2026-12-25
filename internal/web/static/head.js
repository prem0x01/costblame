// Runs before the first paint, so a saved light theme never flashes dark, and
// pages only play their opening motion when they are opened, not when a part of
// them refreshes itself.
(function () {
  "use strict";
  var root = document.documentElement;
  try { if (localStorage.getItem("theme") === "light") root.dataset.theme = "light"; } catch (e) { /* storage is off: stay dark */ }
  root.classList.add("js", "enter");
  window.setTimeout(function () { root.classList.remove("enter"); }, 2600);
})();
