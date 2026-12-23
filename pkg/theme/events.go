package theme

import "html/template"

// sharedTemplates are the templates every theme can include, embedded and
// custom ones: they are parsed into the same set as the themes.
//
// "sablier-events" follows the state of the session from the reverse proxy
// plugin's events stream, when the plugin serves one (.EventsURL): the page
// reloads as soon as the session is ready, or when the state of its instances
// changes, so that the details rendered by Sablier stay current. The page
// should then leave out its <meta http-equiv="refresh"> tag:
//
//	{{ if not .EventsURL }}<meta http-equiv="refresh" content="{{ .RefreshFrequency }}" />{{ end }}
//	...
//	{{ template "sablier-events" . }}
//
// Without the stream (no EventSource in the browser, or a stream that cannot
// be opened), the page reloads every .RefreshFrequency seconds, as with the
// meta tag. Each state is also dispatched as a "sablier:status" DOM event, for
// a theme that updates itself instead.
const sharedTemplates = `{{ define "sablier-events" }}{{ if .EventsURL }}<script>
(function () {
  var refresh = parseInt({{ .RefreshFrequency }}, 10) * 1000;
  var reloadLater = function () { setTimeout(function () { location.reload(); }, refresh); };
  if (!window.EventSource) { reloadLater(); return; }
  var events = new EventSource({{ .EventsURL }});
  var last = null;
  events.addEventListener("ready", function () { events.close(); location.reload(); });
  events.addEventListener("status", function (e) {
    document.dispatchEvent(new CustomEvent("sablier:status", { detail: JSON.parse(e.data) }));
    if (last !== null && e.data !== last) { events.close(); location.reload(); }
    last = e.data;
  });
  events.onerror = function () {
    // A stream that ended is reopened by the browser; one that cannot be
    // opened is closed: fall back to reloading.
    if (events.readyState === EventSource.CLOSED) { reloadLater(); }
  };
})();
</script>{{ end }}{{ end }}`

// sharedBase holds sharedTemplates, parsed once: each set of themes starts
// from a copy of it.
var sharedBase = template.Must(template.New("root").Parse(sharedTemplates))

// newThemeSet returns a new set of themes, with the shared templates.
func newThemeSet() *template.Template {
	// Clone only fails on a template that was executed: sharedBase never is.
	return template.Must(sharedBase.Clone())
}
