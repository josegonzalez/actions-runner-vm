// Shows flash messages that htmx responses send in an HX-Trigger header,
// pauses the tables' refresh while the tab is hidden, and follows logs.
(function () {
  "use strict";

  // flash shows a message. If it is already shown, it is replaced by a new one
  // at the end after an action of the user, so that the page changes and screen
  // readers announce it again. Otherwise it stays as it is: a table's refresh
  // can fail with the same message every 5 seconds.
  function flash(message, kind, fromUser) {
    var area = document.getElementById("flashes");
    if (!area) {
      return;
    }
    var color = kind === "success" ? "alert-success" : "alert-danger";
    var shown = Array.prototype.filter.call(area.children, function (alert) {
      return alert.textContent === message && alert.classList.contains(color);
    });
    if (shown.length > 0 && !fromUser) {
      return;
    }
    shown.forEach(function (alert) {
      alert.remove();
    });
    var div = document.createElement("div");
    div.className = "alert m-0 " + color;
    div.setAttribute("role", kind === "success" ? "status" : "alert");
    div.textContent = message;
    area.appendChild(div);
  }

  // Shows the message of an answer. htmx also fires an event for it, but on the
  // element that sent the request. If the refresh of a table replaced that
  // meanwhile, the event does not reach the page.
  function flashAnswer(xhr, fromUser) {
    var header = xhr.getResponseHeader("HX-Trigger");
    var message = header ? JSON.parse(header)["arvm-flash"] : undefined;
    if (message === undefined) {
      return;
    }
    // A plain message is an error. Others have their kind, as in cookies.
    if (message.m !== undefined) {
      flash(message.m, message.k, fromUser);
    } else {
      flash(message, "error", fromUser);
    }
  }

  document.addEventListener("htmx:beforeRequest", function (evt) {
    // The tables refresh every 5 seconds. Nothing needs to be loaded while
    // nobody can see the page.
    if (document.hidden) {
      evt.preventDefault();
      return;
    }
    var xhr = evt.detail.xhr;
    // The refresh of a table is started by a timer, without an event
    var fromUser = Boolean(evt.detail.requestConfig.triggeringEvent);
    xhr.addEventListener("load", function () {
      flashAnswer(xhr, fromUser);
    });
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
          flash(text.trim() || "Could not follow the logs", "error", true);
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
        flash("Stopped following the logs", "error", true);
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
