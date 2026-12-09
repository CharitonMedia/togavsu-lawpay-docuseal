// Field placement for the DocuSeal signing module. The form works without this script:
// every field is a table row with its page and position typed as percents of the page.
// This script draws the rows as boxes on the page pictures and keeps the two in step:
// drag a field from the list onto a page, drag a box or its corner, or select a box and
// use the keyboard.
(function () {
  "use strict";
  var form = document.getElementById("place");
  if (!form) {
    return;
  }
  var pages = document.querySelectorAll("#pages .page");
  var palette = document.getElementById("palette");
  var paletteSigner = document.getElementById("palette_signer");
  var fieldsTable = document.getElementById("fields");
  var signersTable = document.getElementById("signers");
  var countInput = form.querySelector("input[name=field_count]");

  // Default sizes, in percents of the page, by field type.
  var sizes = {
    signature: [25, 5],
    initials: [8, 4],
    date_signed: [15, 3],
    text: [20, 3],
    checkbox: [3, 2],
    name: [20, 3]
  };
  var typeLabels = {};
  palette.querySelectorAll("button[data-type]").forEach(function (b) {
    typeLabels[b.getAttribute("data-type")] = b.textContent;
  });

  function input(row, part) {
    return row.querySelector("[name$=_" + part + "]");
  }
  function num(row, part) {
    var v = parseFloat(input(row, part).value);
    return isNaN(v) ? null : v;
  }
  function round(v) {
    return Math.round(v * 100) / 100;
  }
  function clamp(v, lo, hi) {
    return Math.min(Math.max(v, lo), hi);
  }

  // Signers: their keys, roles and colors.
  function signerRows() {
    return Array.prototype.slice.call(signersTable.querySelectorAll("tr[data-key]"));
  }
  function signerLabel(row, i) {
    var role = input(row, "role").value.trim();
    return role || "Signer " + (i + 1);
  }
  function colorOf(key) {
    var found = "#1d2433";
    signerRows().forEach(function (row) {
      if (row.getAttribute("data-key") === key) {
        found = input(row, "color").value;
      }
    });
    return found;
  }
  function roleOf(key) {
    var label = "";
    signerRows().forEach(function (row, i) {
      if (row.getAttribute("data-key") === key) {
        label = signerLabel(row, i);
      }
    });
    return label;
  }
  // Keep every signer list (each field row's, and the one for new fields) named as the
  // roles are typed.
  function refreshSignerLists() {
    var rows = signerRows();
    var lists = Array.prototype.slice.call(fieldsTable.querySelectorAll("select[name$=_signer]"));
    lists.push(paletteSigner);
    lists.forEach(function (sel) {
      var current = sel.value;
      rows.forEach(function (row, i) {
        var key = row.getAttribute("data-key");
        var opt = sel.querySelector("option[value='" + key + "']");
        if (!opt) {
          opt = document.createElement("option");
          opt.value = key;
          sel.appendChild(opt);
        }
        opt.textContent = signerLabel(row, i);
      });
      if (current) {
        sel.value = current;
      }
    });
  }

  // Field rows.
  function fieldRows() {
    return Array.prototype.slice.call(fieldsTable.querySelectorAll("tr.field"));
  }
  function isBlank(row) {
    return !input(row, "type").value && !input(row, "page").value.trim();
  }
  // freeRow returns an empty row, adding one by copying the last when none is left.
  function freeRow() {
    var rows = fieldRows();
    for (var i = 0; i < rows.length; i++) {
      if (isBlank(rows[i]) && !input(rows[i], "remove").checked) {
        return rows[i];
      }
    }
    var last = rows[rows.length - 1];
    var n = rows.length;
    var row = last.cloneNode(true);
    row.setAttribute("data-index", String(n));
    row.querySelectorAll("[name]").forEach(function (el) {
      el.name = el.name.replace(/^field_\d+_/, "field_" + n + "_");
      var label = el.getAttribute("aria-label");
      if (label) {
        el.setAttribute("aria-label", label.replace(/\d+/, String(n + 1)));
      }
      if (el.type === "checkbox") {
        el.checked = /_required$/.test(el.name);
      } else if (el.tagName === "SELECT") {
        el.selectedIndex = 0;
      } else {
        el.value = "";
      }
    });
    last.parentNode.appendChild(row);
    countInput.value = String(n + 1);
    watchRow(row);
    return row;
  }

  // Boxes on the pages.
  var boxes = [];
  function pageDiv(n) {
    for (var i = 0; i < pages.length; i++) {
      if (pages[i].getAttribute("data-page") === String(n)) {
        return pages[i];
      }
    }
    return null;
  }
  function draw(focusRow) {
    boxes.forEach(function (b) {
      b.remove();
    });
    boxes = [];
    fieldRows().forEach(function (row) {
      if (input(row, "remove").checked) {
        return;
      }
      var page = pageDiv(num(row, "page"));
      var x = num(row, "x"), y = num(row, "y"), w = num(row, "w"), h = num(row, "h");
      var type = input(row, "type").value;
      if (!page || !type || x === null || y === null || w === null || h === null) {
        return;
      }
      var signer = input(row, "signer").value;
      var color = colorOf(signer);
      var box = document.createElement("div");
      box.className = "box";
      box.tabIndex = 0;
      box.setAttribute("role", "button");
      box.setAttribute("aria-label", (typeLabels[type] || type) + " for " + roleOf(signer) + " on page " + num(row, "page") +
        ". Arrow keys move it, Alt with arrows resizes it, Delete removes it.");
      box.style.left = x + "%";
      box.style.top = y + "%";
      box.style.width = w + "%";
      box.style.height = h + "%";
      box.style.borderColor = color;
      box.style.color = color;
      box.style.background = "rgba(255,255,255,0.6)";
      box.textContent = (typeLabels[type] || type) + " " + roleOf(signer);
      var grip = document.createElement("span");
      grip.className = "grip";
      box.appendChild(grip);
      box.row = row;
      page.appendChild(box);
      boxes.push(box);
      wireBox(box, grip);
      if (focusRow === row) {
        box.focus();
      }
    });
  }

  function setPos(row, x, y) {
    var w = num(row, "w") || 0, h = num(row, "h") || 0;
    input(row, "x").value = round(clamp(x, 0, 100 - w));
    input(row, "y").value = round(clamp(y, 0, 100 - h));
  }
  function setSize(row, w, h) {
    var x = num(row, "x") || 0, y = num(row, "y") || 0;
    input(row, "w").value = round(clamp(w, 1, 100 - x));
    input(row, "h").value = round(clamp(h, 1, 100 - y));
  }

  // place adds a field of a type for the chosen signer at a spot on a page.
  function place(type, page, x, y) {
    var row = freeRow();
    var size = sizes[type] || [20, 3];
    if (paletteSigner.value) {
      input(row, "signer").value = paletteSigner.value;
    }
    input(row, "type").value = type;
    input(row, "page").value = String(page);
    input(row, "w").value = size[0];
    input(row, "h").value = size[1];
    input(row, "required").checked = true;
    setPos(row, x, y);
    draw(row);
  }

  // Dragging a box or its corner with a pointer.
  function wireBox(box, grip) {
    box.addEventListener("pointerdown", function (ev) {
      if (ev.button !== 0) {
        return;
      }
      ev.preventDefault();
      box.focus();
      var row = box.row;
      var rect = box.parentNode.getBoundingClientRect();
      var resize = ev.target === grip;
      var startX = ev.clientX, startY = ev.clientY;
      var x0 = num(row, "x"), y0 = num(row, "y"), w0 = num(row, "w"), h0 = num(row, "h");
      box.setPointerCapture(ev.pointerId);
      function move(e) {
        var dx = (e.clientX - startX) / rect.width * 100;
        var dy = (e.clientY - startY) / rect.height * 100;
        if (resize) {
          setSize(row, w0 + dx, h0 + dy);
        } else {
          setPos(row, x0 + dx, y0 + dy);
        }
        box.style.left = num(row, "x") + "%";
        box.style.top = num(row, "y") + "%";
        box.style.width = num(row, "w") + "%";
        box.style.height = num(row, "h") + "%";
      }
      function up() {
        box.removeEventListener("pointermove", move);
        box.removeEventListener("pointerup", up);
        box.removeEventListener("pointercancel", up);
        draw(row);
      }
      box.addEventListener("pointermove", move);
      box.addEventListener("pointerup", up);
      box.addEventListener("pointercancel", up);
    });
    box.addEventListener("keydown", function (ev) {
      var row = box.row;
      var step = ev.shiftKey ? 5 : 0.5;
      var x = num(row, "x"), y = num(row, "y"), w = num(row, "w"), h = num(row, "h");
      var dx = 0, dy = 0;
      switch (ev.key) {
        case "ArrowLeft": dx = -step; break;
        case "ArrowRight": dx = step; break;
        case "ArrowUp": dy = -step; break;
        case "ArrowDown": dy = step; break;
        case "PageUp":
        case "PageDown":
          var p = num(row, "page") + (ev.key === "PageUp" ? -1 : 1);
          if (pageDiv(p)) {
            input(row, "page").value = String(p);
            draw(row);
          }
          ev.preventDefault();
          return;
        case "Delete":
        case "Backspace":
          input(row, "remove").checked = true;
          draw();
          ev.preventDefault();
          return;
        default:
          return;
      }
      ev.preventDefault();
      if (ev.altKey) {
        setSize(row, w + dx, h + dy);
      } else {
        setPos(row, x + dx, y + dy);
      }
      draw(row);
    });
  }

  // The field list: drag a type onto a page, or press it to add one at the top of page 1.
  palette.querySelectorAll("button[data-type]").forEach(function (b) {
    b.addEventListener("dragstart", function (ev) {
      ev.dataTransfer.setData("text/plain", b.getAttribute("data-type"));
      ev.dataTransfer.effectAllowed = "copy";
    });
    b.addEventListener("click", function () {
      if (pages.length) {
        place(b.getAttribute("data-type"), pages[0].getAttribute("data-page"), 10, 10);
      }
    });
  });
  pages.forEach(function (page) {
    page.addEventListener("dragover", function (ev) {
      ev.preventDefault();
      ev.dataTransfer.dropEffect = "copy";
    });
    page.addEventListener("drop", function (ev) {
      ev.preventDefault();
      var type = ev.dataTransfer.getData("text/plain");
      if (!sizes[type]) {
        return;
      }
      var rect = page.getBoundingClientRect();
      place(type, page.getAttribute("data-page"), (ev.clientX - rect.left) / rect.width * 100,
        (ev.clientY - rect.top) / rect.height * 100);
    });
  });

  function watchRow(row) {
    row.querySelectorAll("input, select").forEach(function (el) {
      el.addEventListener("change", function () {
        draw();
      });
    });
  }
  fieldRows().forEach(watchRow);
  signersTable.querySelectorAll("input, select").forEach(function (el) {
    el.addEventListener("input", function () {
      refreshSignerLists();
      draw();
    });
    el.addEventListener("change", function () {
      refreshSignerLists();
      draw();
    });
  });

  refreshSignerLists();
  if (pages.length) {
    palette.hidden = false;
  }
  draw();
})();
