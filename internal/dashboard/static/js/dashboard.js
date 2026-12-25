// Shows flash messages that htmx responses send in an HX-Trigger header,
// pauses the tables' refresh while the tab is hidden, and follows logs.
(function () {
  "use strict";

  // flash shows a message, unless it is already shown: a table's refresh can
  // fail with the same one every 5 seconds.
  function flash(message, kind) {
    var area = document.getElementById("flashes");
    if (!area) {
      return;
    }
    var color = kind === "success" ? "alert-success" : "alert-danger";
    var shown = Array.prototype.some.call(area.children, function (alert) {
      return alert.textContent === message && alert.classList.contains(color);
    });
    if (shown) {
      return;
    }
    var div = document.createElement("div");
    div.className = "alert m-0 " + color;
    div.setAttribute("role", kind === "success" ? "status" : "alert");
    div.textContent = message;
    area.appendChild(div);
  }

  // The tables refresh every 5 seconds. Nothing needs to be loaded while
  // nobody can see the page.
  document.addEventListener("htmx:beforeRequest", function (evt) {
    if (document.hidden) {
      evt.preventDefault();
    }
  });

  document.addEventListener("arvm-flash", function (evt) {
    var detail = evt.detail || {};
    flash(String(detail.value !== undefined ? detail.value : ""), "error");
  });

  function follow(link) {
    var pane = document.querySelector("[data-logs]");
    var stop = document.querySelector("[data-follow-stop]");
    var status = document.querySelector("[data-follow-status]");
    var controller = new AbortController();
    var first = true;

    function done() {
      link.hidden = false;
      stop.hidden = true;
      status.hidden = true;
    }

    link.hidden = true;
    stop.hidden = false;
    status.hidden = false;
    stop.onclick = function () {
      controller.abort();
    };

    // HX-Request makes the server answer a revoked session with 401 and
    // HX-Redirect, instead of a redirect that fetch would follow silently.
    fetch(link.getAttribute("data-follow"), {
      headers: { "HX-Request": "true" },
      signal: controller.signal,
      credentials: "same-origin"
    }).then(function (resp) {
      var redirect = resp.headers.get("HX-Redirect");
      if (redirect) {
        window.location.href = redirect;
        return;
      }
      if (!resp.ok || !resp.body) {
        return resp.text().then(function (text) {
          flash(text.trim() || "Could not follow the logs", "error");
          done();
        });
      }
      var reader = resp.body.getReader();
      var decoder = new TextDecoder();
      function read() {
        return reader.read().then(function (result) {
          if (result.done) {
            done();
            return;
          }
          var text = decoder.decode(result.value, { stream: true });
          var atEnd = pane.scrollTop + pane.clientHeight >= pane.scrollHeight - 4;
          // The stream starts with the logs that exist
          if (first) {
            pane.textContent = text;
            first = false;
          } else {
            pane.textContent += text;
          }
          if (atEnd) {
            pane.scrollTop = pane.scrollHeight;
          }
          return read();
        });
      }
      return read();
    }).catch(function (err) {
      if (err && err.name !== "AbortError") {
        flash("Stopped following the logs", "error");
      }
      done();
    });
  }

  document.addEventListener("DOMContentLoaded", function () {
    var link = document.querySelector("[data-follow]");
    if (link) {
      link.addEventListener("click", function (evt) {
        evt.preventDefault();
        follow(link);
      });
    }
  });
})();
