---
title: "Waiting page themes"
description: "Change how the waiting page looks, or bring your own theme."
icon: color-swatch
weight: 20
aliases:
  - /strategies/themes/
  - /themes/
  - /how-to-guides/loading-strategies/customize-theme/
---

This guide shows you how to customize the waiting page shown while an instance starts.

```yaml
services:
  sablier:
    image: sablierapp/sablier:{{< version >}}
    restart: always
    volumes:
      - '/var/run/docker.sock:/var/run/docker.sock'
      - '/path/to/my/themes:/etc/sablier/themes'
```

Sablier comes with a set of default themes that you can use.

You can also extend the themes by providing your own, which will be rendered as Go Templates.

## The embedded themes


|       Name        |                                                  Preview                                                  |
| :---------------: | :-------------------------------------------------------------------------------------------------------: |
|      `ghost`      |           ![ghost](/assets/img/ghost.png)           |
|     `shuffle`     |         ![shuffle](/assets/img/shuffle.png)         |
| `hacker-terminal` | ![hacker-terminal](/assets/img/hacker-terminal.png) |
|     `matrix`      |          ![matrix](/assets/img/matrix.png)          |
|      `retro`      |           ![retro](/assets/img/retro.png)           |



## Custom themes locations

`--strategy.dynamic.custom-themes-path` defaults to `/etc/sablier/themes`, so the volume mount
shown at the top of this page is all you need: no extra argument is required. Set the argument
only when you want Sablier to look somewhere else.

If the folder does not exist, Sablier serves the embedded themes and says so at `debug` level,
so leaving the default in place costs nothing when you have no custom themes.

Sablier will recursively search for themes with the `.html` extension.

Symbolic links are followed as long as they are relative and stay inside the folder. Any other
link is ignored, both for themes and for their assets. Sablier does not descend into a linked
directory, except the `..data` directory of a Kubernetes volume (see below).

The folder can be a Kubernetes ConfigMap or Secret volume. Sablier reads the volume's files
through its hidden `..data` directory and ignores the `..<timestamp>` directory, so each theme is
named after its key, such as `brand` for `brand.html`, or after the path that `items[].path` maps
the key to, such as `special/secret` for `special/secret.html`.

Themes are read once, at startup: restart Sablier to pick up a new theme or a change to an
existing one.

## Asset bundling

Sablier bundles external assets at startup when loading custom themes. Any **relative** CSS, JavaScript, or image reference inside a custom `.html` file is read from the same directory tree and inlined directly into the template, so the browser receives a fully self-contained page with no additional requests.

| HTML pattern | What Sablier inlines |
|---|---|
| `<link rel="stylesheet" href="css/style.css">` | `<style>/* contents of css/style.css */</style>` |
| `<script src="js/app.js"></script>` | `<script>/* contents of js/app.js */</script>` |
| `<img src="imgs/logo.png">` | `<img src="data:image/png;base64,...">` |

Paths that are **not** inlined and remain unchanged:

- Absolute URLs: `https://cdn.example.com/style.css`
- Protocol-relative URLs: `//cdn.example.com/style.css`
- Root-relative paths: `/static/style.css`
- Data URIs already present in the HTML: `data:image/png;base64,...`

If a referenced file cannot be found on disk the original tag is kept as-is, so a missing asset causes a broken browser request rather than a startup error.

### Directory layout example

```
/path/to/my/strategies/themes/
├── my-theme.html
├── css/
│   └── style.css
└── imgs/
    ├── logo.png
    └── favicon.png
```

```html
<!-- my-theme.html -->
<!DOCTYPE html>
<html lang="en">
<head>
  <meta http-equiv="refresh" content="{{ .RefreshFrequency }}" />
  <link rel="stylesheet" href="css/style.css">
</head>
<body>
  <img src="imgs/logo.png" alt="Logo">
  <p>Starting {{ .DisplayName }}...</p>
  <script src="js/app.js"></script>
</body>
</html>
```

At startup Sablier reads `css/style.css`, `imgs/logo.png`, and `js/app.js` relative to `my-theme.html` and produces a single self-contained template. External CDN links (e.g. Google Fonts) are left untouched.

## Create a custom theme

Themes are served using [Go Templates](https://pkg.go.dev/text/template). A theme can read the values below but cannot call methods on them: use `{{ $instance.Error }}`, not `{{ $instance.Error.Error }}`.

### Available Go template values

| Template Key                                  | Template Value                                                                                                      | Go Template Usage                                                                        |
| --------------------------------------------- | ------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------- |
| `.DisplayName`                                | The display name configured for the session                                                                         | `{{ .DisplayName }}`                                                                     |
| `.InstanceStates`                             | An array of `RenderOptionsInstanceState` that represents the state of each required instances                       | `{{- range $i, $instance := .InstanceStates }}{{ end -}}`                                |
| `.SessionDuration`                            | The humanized session duration from a [time.Duration](https://pkg.go.dev/time#Duration)                             | `{{ .SessionDuration }}`                                                                 |
| `.RefreshFrequency`                           | The refresh frequency for the page. See [The `<meta http-equiv="refresh" />` tag](#the-meta-http-equivrefresh--tag) | `<meta http-equiv="refresh" content="{{ .RefreshFrequency }}" />`                        |
| `.Version`                                    | Sablier version as a string                                                                                         | `{{ .Version }}`                                                                         |
| `.RenderedAt`                                 | The server time at which the page was rendered, a [time.Time](https://pkg.go.dev/time#Time)                         | `{{ .RenderedAt.Format "15:04" }}`                                                       |
| `$RenderOptionsInstanceState.Name`            | The name of the instance loading                                                                                    | `{{- range $i, $instance := .InstanceStates }}{{ $instance.Name }}{{ end -}}`            |
| `$RenderOptionsInstanceState.CurrentReplicas` | The number of current replicas of the instance loading                                                              | `{{- range $i, $instance := .InstanceStates }}{{ $instance.CurrentReplicas }}{{ end -}}` |
| `$RenderOptionsInstanceState.DesiredReplicas` | The number of desired replicas of the instance loading                                                              | `{{- range $i, $instance := .InstanceStates }}{{ $instance.DesiredReplicas }}{{ end -}}` |
| `$RenderOptionsInstanceState.Status`          | The status of the instance loading, `ready` or `not-ready`                                                          | `{{- range $i, $instance := .InstanceStates }}{{ $instance.Status }}{{ end -}}`          |
| `$RenderOptionsInstanceState.Error`           | The error trigger by this instance which won't be able to load                                                      | `{{- range $i, $instance := .InstanceStates }}{{ $instance.Error }}{{ end -}}`           |
| `$RenderOptionsInstanceState.StartedAt`       | When Sablier started the instance for the current session, zero once it is ready and when it was already running   | `{{- range $i, $instance := .InstanceStates }}{{ $instance.StartedAt.Format "15:04" }}{{ end -}}` |
| `$RenderOptionsInstanceState.TypicalStartup`  | The median time the instance took to be served over its last starts, zero until three starts were observed          | `{{- range $i, $instance := .InstanceStates }}{{ $instance.TypicalStartup }}{{ end -}}`  |

### Startup timing

Sablier remembers when it started each instance of the session (`StartedAt`) and learns how long the instance usually takes to be served (`TypicalStartup`, the median of its last seven observed starts, `sablier.ready-after` included). A theme can tell the visitor how long the wait should last, and say so when a start takes longer than usual:

```html
{{- range .InstanceStates }}
  {{- if and (not .StartedAt.IsZero) .TypicalStartup }}
    <p data-elapsed="{{ ($.RenderedAt.Sub .StartedAt).Seconds }}" data-typical="{{ .TypicalStartup.Seconds }}">
      Started {{ ($.RenderedAt.Sub .StartedAt).Round 1000000000 }} ago, usually ready in {{ .TypicalStartup.Round 1000000000 }}.
    </p>
  {{- end }}
{{- end }}
```

Measure elapsed times against `.RenderedAt` rather than in the browser: the visitor's clock may be off. `StartedAt` is zero once the instance is ready or completed. Templates have no arithmetic: to compare the two durations (a progress bar, a "longer than usual" message), render them as data attributes and let a script do it, as the theme of [`examples/custom-theme`](https://github.com/sablierapp/sablier/tree/main/examples/custom-theme) does. The startup timing is part of `.InstanceStates`, so it needs `show_details`.

What Sablier learns has limits a theme should allow for:

- **A start ends at the first request that sees the instance ready.** A page that keeps refreshing measures it to within its refresh frequency. When nobody checks the instance while it starts (a single request, a closed tab, a crawler), the start is measured when the next request comes, possibly long after the instance was ready. Each start counts once, however many requests see it complete, and `TypicalStartup` stays zero until three starts were observed, so that one late measure cannot set it alone; with few starts, one late measure can still move it.
- **Some starts are not learned.** When Sablier did not dispatch the start itself (the instance was already running when the session began, or the session was recorded by a version that did not keep start times), `StartedAt` is the first check that found the instance not ready, and that start is not learned. In scale mode, the idle replicas report ready when the start is dispatched, so scale-mode wakes are not learned either.
- **Memory only.** `TypicalStartup` is zero again after a restart until each instance has started three times. When several Sablier replicas share a store (Valkey), each learns its own value from the requests it serves, so the page can show different values between refreshes.

### The `<meta http-equiv="refresh" />` tag

The auto-refresh is accomplished using the [HTML <meta> http-equiv Attribute](https://www.w3schools.com/tags/att_meta_http_equiv.asp).

> Defines a time interval for the document to refresh itself.

The first step to creating your own theme is to include the `HTML <meta> http-equiv Attribute` as follows:

```html
<head>
  ...
  <meta http-equiv="refresh" content="{{ .RefreshFrequency }}" />
  ...
</head>
```

## The `showDetails` option

If `showDetails` is set to `false`, the `.InstanceStates` will be an empty array.

## How to load your custom theme

You can load themes by specifying their name and relative path from the `--strategy.dynamic.custom-themes-path` value.

```bash
/my/custom/strategies/themes/
├── custom1.html      # custom1
├── custom2.html      # custom2
└── special
    └── secret.html   # special/secret
```

For example:

```bash
curl 'http://localhost:10000/api/strategies/dynamic?session_duration=1m&names=nginx&theme=custom1'
```

## See the available themes from the API

The themes endpoint is served at `/api/themes` (the legacy path `/api/dynamic/themes` still
works). It returns every loaded theme, embedded and custom alike, in a single sorted list.

```bash
curl 'http://localhost:10000/api/themes'
```

With the layout shown in [How to load your custom theme](#how-to-load-your-custom-theme):

```json
{
  "themes": [
    "custom1",
    "custom2",
    "ghost",
    "hacker-terminal",
    "matrix",
    "retro",
    "shuffle",
    "special/secret"
  ]
}
```

See the [API reference](/reference/api/) for the full `themes` endpoint documentation.

## Design your theme in the browser

To build and preview a theme visually, use the **[Sablier theme editor](https://editor.sablierapp.dev)**, then export the HTML into your themes folder.