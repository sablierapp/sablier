package theme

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

// parseShared parses sharedTemplates into the set of the themes.
func (t *Themes) parseShared() error {
	_, err := t.themes.Parse(sharedTemplates)
	return err
}
