// Tagarr UI helpers. Loaded as a separate file so the Content-Security-Policy can forbid inline scripts.
(function () {
  "use strict";
  var csrf = function () {
    var m = document.querySelector('meta[name="csrf-token"]');
    return m ? m.content : "";
  };

  // Drag and drop ordering of the provider cards. Only the handle starts a drag so the inputs stay usable.
  var dragged = null;
  document.addEventListener("mousedown", function (e) {
    var h = e.target.closest && e.target.closest(".provider .handle");
    if (h) h.closest(".provider").setAttribute("draggable", "true");
  });
  document.addEventListener("dragstart", function (e) {
    var li = e.target.closest && e.target.closest(".provider");
    if (!li) return;
    dragged = li;
    li.classList.add("dragging");
    e.dataTransfer.effectAllowed = "move";
    e.dataTransfer.setData("text/plain", li.dataset.name);
  });
  document.addEventListener("dragover", function (e) {
    if (!dragged) return;
    var over = e.target.closest && e.target.closest(".provider");
    if (!over || over === dragged || over.parentNode !== dragged.parentNode) return;
    e.preventDefault();
    var r = over.getBoundingClientRect();
    var after = e.clientY > r.top + r.height / 2;
    over.parentNode.insertBefore(dragged, after ? over.nextSibling : over);
  });
  document.addEventListener("drop", function (e) {
    if (dragged) e.preventDefault();
  });
  document.addEventListener("dragend", function () {
    if (!dragged) return;
    var list = dragged.parentNode;
    dragged.classList.remove("dragging");
    dragged.removeAttribute("draggable");
    dragged = null;
    var body = new URLSearchParams();
    list.querySelectorAll(".provider").forEach(function (li) { body.append("names", li.dataset.name); });
    // htmx.ajax swaps the re-rendered list (fresh priorities and arrow states) in place.
    if (window.htmx) {
      htmx.ajax("POST", "/sources/order", { target: "#provider-list", swap: "outerHTML", values: { names: body.getAll("names") }, headers: { "X-CSRF-Token": csrf() } });
    }
  });

  // Live preview of image URLs: the browser loads the image straight from its URL (Tagarr never fetches it).
  var showPreview = function (input) {
    var img = document.getElementById(input.dataset.preview);
    if (!img) return;
    var v = input.value.trim();
    if (/^https?:\/\/\S+$/i.test(v)) {
      img.classList.remove("empty", "broken");
      if (img.getAttribute("src") !== v) img.src = v;
    } else {
      img.removeAttribute("src");
      img.classList.add("empty");
    }
  };
  document.addEventListener("input", function (e) {
    if (e.target.matches && e.target.matches("input[data-preview]")) showPreview(e.target);
  });
  // load/error don't bubble: listen in the capture phase.
  document.addEventListener("error", function (e) {
    if (e.target.matches && e.target.matches("img.preview") && e.target.getAttribute("src")) e.target.classList.add("broken");
  }, true);
  document.addEventListener("load", function (e) {
    if (e.target.matches && e.target.matches("img.preview")) e.target.classList.remove("broken");
  }, true);

  // Confirmation for destructive forms.
  document.addEventListener("submit", function (e) {
    var msg = e.target.dataset && e.target.dataset.confirm;
    if (msg && !window.confirm(msg)) e.preventDefault();
  }, true);

  // "Add track" reveals the next empty row of its track list.
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("button.add-track");
    if (!b) return;
    var form = b.closest("form"), row = form && form.querySelector("tr.new-row[hidden]");
    if (!row) return;
    row.hidden = false;
    row.querySelector("input[name=title]").focus();
    if (!form.querySelector("tr.new-row[hidden]")) b.hidden = true;
  });

  // Live counters ([data-poll]) don't poll in a background tab and refresh as soon as it is shown again.
  document.addEventListener("htmx:beforeRequest", function (e) {
    var el = e.detail && e.detail.elt;
    if (document.hidden && el && el.hasAttribute && el.hasAttribute("data-poll")) e.preventDefault();
  });
  document.addEventListener("visibilitychange", function () {
    if (!document.hidden) document.dispatchEvent(new CustomEvent("tagarr:visible"));
  });

  // Click a URL to copy it.
  document.addEventListener("click", function (e) {
    var c = e.target.closest && e.target.closest("code.copy");
    if (!c || !navigator.clipboard) return;
    navigator.clipboard.writeText(c.textContent).then(function () {
      c.classList.add("copied");
      c.title = "Copied";
    });
  });
})();
