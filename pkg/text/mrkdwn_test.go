package text

import "testing"

func TestMarkdownToMrkdwn(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name: "real DSM report with en-dash lists, blank lines, code and links",
			input: "Вчера:\n" +
				"– Выкатил на прод перевод `dailyrent-hub-frontend` на Node.js 26 ([CD-303583](https://jira.cian.tech/browse/CD-303583))\n" +
				"– По Paygine дорабатывал хаб ([CD-300791](https://jira.cian.tech/browse/CD-300791)) и чекаут ([CD-300790](https://jira.cian.tech/browse/CD-300790))\n\n" +
				"Сегодня:\n" +
				"– Чекаут ([CD-300790](https://jira.cian.tech/browse/CD-300790)) прошёл девтестинг – довожу до RFB",
			want: "Вчера:\n" +
				"– Выкатил на прод перевод `dailyrent-hub-frontend` на Node.js 26 (<https://jira.cian.tech/browse/CD-303583|CD-303583>)\n" +
				"– По Paygine дорабатывал хаб (<https://jira.cian.tech/browse/CD-300791|CD-300791>) и чекаут (<https://jira.cian.tech/browse/CD-300790|CD-300790>)\n\n" +
				"Сегодня:\n" +
				"– Чекаут (<https://jira.cian.tech/browse/CD-300790|CD-300790>) прошёл девтестинг – довожу до RFB",
		},
		{
			name:  "CRLF and CR line endings normalized while preserving blank lines",
			input: "Line 1\r\nLine 2\r\n\r\nLine 3\rLine 4",
			want:  "Line 1\nLine 2\n\nLine 3\nLine 4",
		},
		{
			name:  "blockquote with link and code does not merge following line",
			input: "> quote with [link](https://example.com) and `code` and **bold**\nreply line",
			want:  "> quote with <https://example.com|link> and `code` and *bold*\nreply line",
		},
		{
			name:  "nested blockquote from write-like-me preserved",
			input: "> > Не считаю, что диплинк это костыль.\n> все равно имхо лучше так не делать",
			want:  "> > Не считаю, что диплинк это костыль.\n> все равно имхо лучше так не делать",
		},
		{
			name:  "existing Slack tokens preserved untouched",
			input: "Привет <@U12345>, <@W999>, <#C123|general>, <!here>, <https://a.com/x_y|label>",
			want:  "Привет <@U12345>, <@W999>, <#C123|general>, <!here>, <https://a.com/x_y|label>",
		},
		{
			name:  "bare URLs and identifiers preserved",
			input: "See https://a.com/foo_bar_baz and foo_bar_baz and foo__bar__baz and 2*3*4 and a*b*c and arr[i](arg)",
			want:  "See https://a.com/foo_bar_baz and foo_bar_baz and foo__bar__baz and 2*3*4 and a*b*c and arr[i](arg)",
		},
		{
			name:  "bare URL in parentheses keeps outer parentheses",
			input: "См. (https://a.com/foo_bar).",
			want:  "См. (https://a.com/foo_bar).",
		},
		{
			name:  "inline formatting styles",
			input: "**bold** *italic* ***both*** __bold2__ ~~strike~~",
			want:  "*bold* _italic_ *_both_* *bold2* ~strike~",
		},
		{
			name:  "nested bold and italic",
			input: "**a *b*** and *c **d***",
			want:  "*a _b_* and _c *d*_",
		},
		{
			name:  "delimiters inside code spans ignored",
			input: "**bold `**` bold** and `*not italic*`",
			want:  "*bold `**` bold* and `*not italic*`",
		},
		{
			name:  "headings converted to bold without double wrapping",
			input: "# Title\n## **Already Bold**\n### Trailing ###\n#### C# Notes",
			want:  "*Title*\n*Already Bold*\n*Trailing*\n*C# Notes*",
		},
		{
			name:  "horizontal rules preserved verbatim",
			input: "---\n***\n___\n- - -\n* * *",
			want:  "---\n***\n___\n- - -\n* * *",
		},
		{
			name:  "list prefixes preserved and inline content converted",
			input: "- **one**\n* **two** and *three*\n+ [link](https://example.com)\n1. **numbered**\n2) *paren*\n– **en-dash**\n— **em-dash**",
			want:  "- *one*\n* *two* and _three_\n+ <https://example.com|link>\n1. *numbered*\n2) _paren_\n– *en-dash*\n— *em-dash*",
		},
		{
			name:  "links with balanced parens, title, same-text, empty-text, and escaping",
			input: `[wiki](https://en.wikipedia.org/wiki/Foo_(bar)) [titled](https://ex.com/a|b>c "hi") [https://ex.com](https://ex.com) [](https://ex.com/empty) [a > b](https://ex.com/gt) ![img](https://ex.com/a.png)`,
			want:  `<https://en.wikipedia.org/wiki/Foo_(bar)|wiki> <https://ex.com/a%7Cb%3Ec|titled> <https://ex.com> <https://ex.com/empty> <https://ex.com/gt|a &gt; b> <https://ex.com/a.png|img>`,
		},
		{
			name: "fenced code blocks strip language tag and keep body untouched",
			input: "Before **bold**\n```go\n**not bold**\n[not](https://example.com)\n# not heading\n```\nAfter **bold**\n~~~python\n*not italic*\n~~~",
			want:  "Before *bold*\n```\n**not bold**\n[not](https://example.com)\n# not heading\n```\nAfter *bold*\n```\n*not italic*\n```",
		},
		{
			name:  "inline triple backticks not mistaken for fence",
			input: "Use ```**code**``` then **bold**",
			want:  "Use ```**code**``` then *bold*",
		},
		{
			name:  "slack mrkdwn link with spaces in label preserved",
			input: "See <https://example.com/path_a|Click here> and *not* **bold**",
			want:  "See <https://example.com/path_a|Click here> and _not_ *bold*",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MarkdownToMrkdwn(tt.input)
			if got != tt.want {
				t.Errorf("MarkdownToMrkdwn() =\n%q\nwant:\n%q", got, tt.want)
			}
		})
	}
}
