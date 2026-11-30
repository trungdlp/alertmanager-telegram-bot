# Message templates

Notifications are rendered with Go [`html/template`](https://pkg.go.dev/html/template) into Telegram's HTML parse mode. The built-in templates are in [`internal/render/templates/default.tmpl`](../internal/render/templates/default.tmpl); a custom example is in [`examples/templates/custom.tmpl`](../examples/templates/custom.tmpl).

## Template sets

A template set `NAME` is a group of named templates:

| Template | Required | Data | Rendered |
| --- | --- | --- | --- |
| `NAME.header` | yes | `Data` | once, at the top |
| `NAME.alert` | yes | `Alert` | once per alert, firing alerts first, then resolved |
| `NAME.footer` | no | `Data` | once, at the bottom |
| `NAME.details` | no | `Alert` | once per alert for the Details button; falls back to `default.details` |

Built-in sets:

- `default`: header with status, count, instance (when several are configured) and group labels; per alert severity, summary, description, labels and times.
- `compact`: one line per alert.
- `classic`: field per line (`Severity`, `Date/Time`, `Alert`, `Description`, `Runbook`, `Details` with every label), header `[FIRING] alertname on instance`. Pair it with `timezone` and `templates.time_format` (for example `"Mon 02 Jan 15:04:05 -07 2006"`) to match an existing relay format.

Select a set per destination with `destinations[].template`. At startup the bot refuses to run if a destination names a set without `.header` and `.alert`.

The output of each template is trimmed of leading and trailing whitespace. Header, alerts and footer are joined with a blank line.

## Overriding or adding sets

1. Put one or more `*.tmpl` files in a directory and set `templates.dir` to it.
2. All `*.tmpl` files are parsed in lexical file name order **after** the built-in templates. A `{{ define "default.alert" }}` in your file replaces the built-in one; new names add a set.
3. Point destinations at the set: `template: team`.
4. Run `alertmanager-telegram-bot -config config.yaml -check-config` to catch parse errors and missing sets.

Templates are loaded once at startup.

## Data model

### Header and footer: `Data`

| Field | Type | Description |
| --- | --- | --- |
| `.Instance` | string | Alertmanager instance name. |
| `.Instances` | []string | All configured instance names. |
| `.Destination` | string | Destination name. |
| `.Status` | string | `firing` or `resolved` (notification status). |
| `.Receiver` | string | Alertmanager receiver name. |
| `.GroupKey` | string | Alertmanager group key. |
| `.GroupLabels` | map | Group labels. |
| `.CommonLabels` | map | Labels shared by all alerts. |
| `.CommonAnnotations` | map | Annotations shared by all alerts. |
| `.ExternalURL` | string | The instance's `external_url`. |
| `.Alerts` | []Alert | All alerts in the payload. |
| `.Firing` | []Alert | Firing alerts. |
| `.Resolved` | []Alert | Resolved alerts. |
| `.TruncatedAlerts` | int | Alerts dropped by Alertmanager (`max_alerts`). |
| `.GroupLabelsExceptAlertname` | []Pair | Method: group labels without `alertname`, sorted. |

### Per alert: `Alert`

| Field | Type | Description |
| --- | --- | --- |
| `.Status` | string | `firing` or `resolved`. |
| `.Labels` | map | Alert labels. |
| `.Annotations` | map | Alert annotations. |
| `.StartsAt` | time.Time | Start time. |
| `.EndsAt` | time.Time | End time (meaningful when resolved). |
| `.GeneratorURL` | string | Link to the source (Prometheus graph). |
| `.Fingerprint` | string | Alert fingerprint. |

Maps are `map[string]string`: use `index .Labels "severity"` or `.Labels.severity`. A missing key renders as an empty string. A `Pair` has `.Name` and `.Value`.

## Functions

| Function | Signature | Description |
| --- | --- | --- |
| `upper` | `upper s` | Upper case. |
| `lower` | `lower s` | Lower case. |
| `title` | `title s` | Upper cases the first character (UTF-8 safe). |
| `join` | `join list sep` | `strings.Join`. |
| `formatTime` | `formatTime t` | Time in `timezone` with `templates.time_format`; `?` for a zero time. |
| `since` | `since t` | Compact duration from `t` to now, e.g. `1d2h`, `45m`, `30s`; `?` for a zero time. |
| `duration` | `duration a b` | Compact duration from `a` to `b`; `?` if either is zero. |
| `labelsExcept` | `labelsExcept map "a" "b" ...` | Sorted pairs without the named keys. |
| `sortedPairs` | `sortedPairs map` | All pairs sorted by key. |
| `truncate` | `truncate n s` | At most `n` characters, `…` appended when cut. |
| `severityEmoji` | `severityEmoji s` | 🔴 critical/page/emergency/fatal, 🟠 error/high/major, 🟡 warning/warn/medium/minor, 🔵 info/informational/low/none, ⚪ anything else. Case insensitive. |

Standard template functions (`len`, `index`, `eq`, `gt`, `printf`, `with`, `range`, ...) are available too.

## Escaping rules

- `html/template` escapes values by context. Label and annotation values in text are HTML escaped, so `<script>` is shown literally and cannot inject markup.
- Values inside `href="..."` are URL sanitized: anything that is not a safe URL scheme becomes `#ZgotmplZ`.
- There is no function to output raw HTML. Markup must come from the template itself.
- Telegram accepts only a small subset of HTML. Use only: `<b>`, `<i>`, `<u>`, `<s>`, `<a href="...">`, `<code>`, `<pre>`, `<blockquote>`, `<tg-spoiler>`. There is no `<br>` or `<p>`: use newlines.
- Any other tag, or unbalanced tags, makes Telegram reject the message with `400 Bad Request: can't parse entities`. Such errors are not retried; the notification is dropped and counted in `amtg_notifications_failed_total`. Test new templates against a test chat first.
- HTML comments are removed by `html/template`. Use `{{/* ... */}}` for template comments.

## Length limits and splitting

Telegram allows 4096 UTF-16 code units per message (emoji outside the Basic Multilingual Plane count as 2). The renderer (`internal/render/html.go`):

1. Packs header, alert blocks and footer into messages of at most 4096 units (minus a small reserve for the page marker), separated by blank lines, splitting only between blocks. When a notification needs several messages, each starts with a page marker such as `(1/3)`.
2. Truncates a single block that is longer than a message on its own, without cutting a tag or an entity, closing open tags and appending `…`.
3. Produces at most **5** messages. Alerts that do not fit are counted and the last message ends with `… N more alerts not shown. Open Alertmanager for the full list.` A footer that does not fit is dropped.
4. Puts the inline keyboard on the last message. Status lines (silences, acknowledgement, resolved) are appended to that message later, and its text is truncated so the total stays within one message.
5. The Details view replaces the last message's text with the `.details` rendering of all alerts, truncated to one message.

Lengths are computed on the HTML source, which is longer than what Telegram counts after parsing, so the limit is conservative.

Use Alertmanager's `max_alerts` on the webhook receiver to keep very large groups readable; the default footer shows `TruncatedAlerts`.

## Example

A set named `team` (from `examples/templates/custom.tmpl`):

```gotemplate
{{ define "team.header" -}}
{{ if eq .Status "firing" }}🚨{{ else }}✅{{ end }} <b>[{{ .Status | upper }}] {{ .CommonLabels.alertname }}</b> ({{ len .Alerts }})
{{- end }}

{{ define "team.alert" -}}
{{ severityEmoji (index .Labels "severity") }} {{ with index .Annotations "summary" }}{{ . }}{{ else }}{{ index .Labels "alertname" }}{{ end }}
{{- with index .Labels "instance" }}
host: <code>{{ . }}</code>{{ end }}
started {{ since .StartsAt }} ago
{{- end }}

{{ define "team.footer" }}{{ end }}
```

Configuration:

```yaml
templates:
  dir: /etc/alertmanager-telegram-bot/templates
destinations:
  - name: team
    chat_id: -1001234567890
    template: team
```

Overriding only the built-in alert block, keeping the default header:

```gotemplate
{{ define "default.alert" -}}
{{ severityEmoji (index .Labels "severity") }} <b>{{ .Labels.alertname }}</b>
{{- with .Annotations.summary }}
{{ . }}{{ end }}
{{- with .GeneratorURL }}
<a href="{{ . }}">source</a>{{ end }}
{{- end }}
```
