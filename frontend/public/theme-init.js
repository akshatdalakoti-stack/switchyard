// Apply the saved theme before first paint to avoid a flash. A separate
// file (not an inline script) so the Content-Security-Policy can forbid
// inline scripts.
(function () {
  var t = localStorage.getItem("gopaycore.theme");
  if (!t) t = matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
  document.documentElement.dataset.theme = t;
})();
