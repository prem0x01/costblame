// First-run page: the link in the server log carries the setup token after "#",
// which browsers never send to a server. Fill it in, then drop it from the
// address bar and the history.
(function () {
  "use strict";
  var input = document.getElementById("setup-token");
  if (!input || !location.hash) return;
  var token = new URLSearchParams(location.hash.slice(1)).get("token");
  history.replaceState(null, "", location.pathname);
  if (!token) return;
  input.value = token;
  document.getElementById("token-help").hidden = true;
  document.getElementById("token-filled").hidden = false;
  document.querySelector("[name=username]").focus();
})();
