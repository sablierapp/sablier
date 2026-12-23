package theme_test

import (
	"bytes"
	"testing"
	"testing/fstest"
	"time"

	"github.com/neilotoole/slogt"
	"github.com/sablierapp/sablier/pkg/theme"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func renderPage(t *testing.T, themes *theme.Themes, name string, opts theme.Options) string {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, themes.Render(name, opts, &out))
	return out.String()
}

func TestThemes_RenderEventsURL(t *testing.T) {
	themes, err := theme.New(slogt.New(t))
	require.NoError(t, err)

	for _, name := range themes.List() {
		t.Run(name, func(t *testing.T) {
			t.Run("without an events URL: the meta refresh, no stream", func(t *testing.T) {
				page := renderPage(t, themes, name, theme.Options{RefreshFrequency: 5 * time.Second})
				assert.Contains(t, page, `<meta http-equiv="refresh" content="5" />`)
				assert.NotContains(t, page, "EventSource")
			})

			t.Run("with an events URL: the stream, no meta refresh", func(t *testing.T) {
				page := renderPage(t, themes, name, theme.Options{RefreshFrequency: 5 * time.Second, EventsURL: ".sablier/events"})
				assert.NotContains(t, page, `http-equiv="refresh"`)
				assert.Contains(t, page, `new EventSource(".sablier/events")`)
				// The fallback reloads every RefreshFrequency seconds.
				assert.Contains(t, page, `parseInt("5", 10) * 1000`)
			})
		})
	}
}

func TestThemes_RenderEventsURLIsEscaped(t *testing.T) {
	themes, err := theme.New(slogt.New(t))
	require.NoError(t, err)

	page := renderPage(t, themes, "ghost", theme.Options{EventsURL: `"</script><script>alert(1)//`})

	assert.NotContains(t, page, "<script>alert(1)")
}

func TestThemes_CustomThemeIncludesSablierEvents(t *testing.T) {
	custom := fstest.MapFS{"mine.html": &fstest.MapFile{Data: []byte(
		`<html><body>Starting {{ .DisplayName }}{{ template "sablier-events" . }}</body></html>`,
	)}}
	themes, err := theme.NewWithCustomThemes(custom, slogt.New(t))
	require.NoError(t, err)

	assert.Contains(t, renderPage(t, themes, "mine", theme.Options{EventsURL: ".sablier/events"}), "new EventSource(")
	assert.NotContains(t, renderPage(t, themes, "mine", theme.Options{}), "EventSource")
	assert.NotContains(t, themes.List(), "sablier-events", "the shared template is not a theme")
}
