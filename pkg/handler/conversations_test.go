package handler

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/korotovsky/slack-mcp-server/pkg/test/util"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/param"
	"github.com/openai/openai-go/responses"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestIntegrationConversations(t *testing.T) {
	sseKey := uuid.New().String()
	require.NotEmpty(t, sseKey, "sseKey must be generated for integration tests")
	apiKey := os.Getenv("SLACK_MCP_OPENAI_API")
	require.NotEmpty(t, apiKey, "SLACK_MCP_OPENAI_API must be set for integration tests")

	cfg := util.MCPConfig{
		SSEKey:             sseKey,
		MessageToolEnabled: true,
		MessageToolMark:    true,
	}

	mcp, err := util.SetupMCP(cfg)
	if err != nil {
		t.Fatalf("Failed to set up MCP server: %v", err)
	}
	fwd, err := util.SetupForwarding(context.Background(), "http://"+mcp.Host+":"+strconv.Itoa(mcp.Port))
	if err != nil {
		t.Fatalf("Failed to set up ngrok forwarding: %v", err)
	}
	defer fwd.Shutdown()
	defer mcp.Shutdown()

	client := openai.NewClient(option.WithAPIKey(apiKey))
	ctx := context.Background()

	type matchingRule struct {
		csvFieldName    string
		csvFieldValueRE string
		RowPosition     *int
		TotalRows       *int
	}

	type tc struct {
		name                            string
		input                           string
		expectedToolName                string
		expectedToolOutputMatchingRules []matchingRule
		expectedLLMOutputMatchingRules  []string
	}

	cases := []tc{
		{
			name:             "Test conversations_history tool",
			input:            "Provide a list of slack messages from #testcase-1",
			expectedToolName: "conversations_history",
			expectedToolOutputMatchingRules: []matchingRule{
				{
					csvFieldName:    "Text",
					csvFieldValueRE: "^message 3$",
				},
				{
					csvFieldName:    "Text",
					csvFieldValueRE: "^message 2$",
				},
				{
					csvFieldName:    "Text",
					csvFieldValueRE: "^message 1$",
				},
			},
			expectedLLMOutputMatchingRules: []string{
				"message 1", "message 2", "message 3",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params := responses.ResponseNewParams{
				Model: "gpt-4.1-mini",
				Tools: []responses.ToolUnionParam{
					{
						OfMcp: &responses.ToolMcpParam{
							ServerLabel: "slack-mcp-server",
							ServerURL:   fmt.Sprintf("%s://%s/sse", fwd.URL.Scheme, fwd.URL.Host),
							RequireApproval: responses.ToolMcpRequireApprovalUnionParam{
								OfMcpToolApprovalSetting: param.NewOpt("never"),
							},
							Headers: map[string]string{
								"Authorization": "Bearer " + sseKey,
							},
						},
					},
				},
				Input: responses.ResponseNewParamsInputUnion{
					OfString: openai.String(tc.input),
				},
			}

			resp, err := client.Responses.New(ctx, params)
			require.NoError(t, err, "API call failed")

			assert.NotNil(t, resp.Status, "completed")

			var llmOutput strings.Builder
			var toolOutput strings.Builder
			for _, out := range resp.Output {
				if out.Type == "message" && out.Role == "assistant" {
					for _, c := range out.Content {
						if c.Type == "output_text" {
							llmOutput.WriteString(c.Text)
						}
					}
				}
				if out.Type == "mcp_call" && out.Name == tc.expectedToolName {
					toolOutput.WriteString(out.Output)
				}
			}

			require.NotEmpty(t, toolOutput, "no tool output captured")

			// Parse CSV
			reader := csv.NewReader(strings.NewReader(toolOutput.String()))
			rows, err := reader.ReadAll()
			require.NoError(t, err, "failed to parse CSV")

			header := rows[0]
			dataRows := rows[1:]
			colIndex := map[string]int{}
			for i, col := range header {
				colIndex[col] = i
			}

			for _, rule := range tc.expectedToolOutputMatchingRules {
				if rule.TotalRows != nil && *rule.TotalRows > 0 {
					assert.Equalf(t, *rule.TotalRows, len(dataRows),
						"expected %d data rows, got %d", rule.TotalRows, len(dataRows))
				}

				idx, ok := colIndex[rule.csvFieldName]
				require.Truef(t, ok, "CSV did not contain column %q, toolOutput: %q", rule.csvFieldName, toolOutput.String())

				re, err := regexp.Compile(rule.csvFieldValueRE)
				require.NoErrorf(t, err, "invalid regex %q", rule.csvFieldValueRE)

				if rule.RowPosition != nil && *rule.RowPosition >= 0 {
					require.Lessf(t, rule.RowPosition, len(dataRows), "RowPosition %d out of range (only %d data rows)", rule.RowPosition, len(dataRows))
					value := dataRows[*rule.RowPosition][idx]
					assert.Regexpf(t, re, value, "row %d, column %q: expected to match %q, got %q",
						rule.RowPosition, rule.csvFieldName, rule.csvFieldValueRE, value)
					continue
				}

				found := false
				for _, row := range dataRows {
					if idx < len(row) && re.MatchString(row[idx]) {
						found = true
						break
					}
				}
				assert.Truef(t, found, "no row in column %q matched %q; full CSV:\n%s",
					rule.csvFieldName, rule.csvFieldValueRE, toolOutput.String())
			}

			for _, pattern := range tc.expectedLLMOutputMatchingRules {
				re, err := regexp.Compile(pattern)
				require.NoErrorf(t, err, "invalid LLM regex %q", pattern)
				assert.Regexpf(t, re, llmOutput.String(), "LLM output did not match regex %q; output:\n%s",
					pattern, llmOutput.String())
			}
		})
	}
}

func TestUnitParseFlexibleDate(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantDate string
		wantErr  bool
	}{
		// Standard formats (existing)
		{
			name:     "YYYY-MM-DD",
			input:    "2025-07-15",
			wantDate: "2025-07-15",
			wantErr:  false,
		},
		{
			name:     "YYYY/MM/DD",
			input:    "2025/07/15",
			wantDate: "2025-07-15",
			wantErr:  false,
		},

		// New flexible month-year formats
		{
			name:     "Month Year - July 2025",
			input:    "July 2025",
			wantDate: "2025-07-01",
			wantErr:  false,
		},
		{
			name:     "Year Month - 2025 July",
			input:    "2025 July",
			wantDate: "2025-07-01",
			wantErr:  false,
		},
		{
			name:     "Abbreviated Month Year - Jul 2025",
			input:    "Jul 2025",
			wantDate: "2025-07-01",
			wantErr:  false,
		},
		{
			name:     "Year Abbreviated Month - 2025 Jul",
			input:    "2025 Jul",
			wantDate: "2025-07-01",
			wantErr:  false,
		},
		{
			name:     "Case insensitive - july 2025",
			input:    "july 2025",
			wantDate: "2025-07-01",
			wantErr:  false,
		},
		{
			name:     "Case insensitive - JULY 2025",
			input:    "JULY 2025",
			wantDate: "2025-07-01",
			wantErr:  false,
		},

		// Day-Month-Year formats
		{
			name:     "1-July-2025",
			input:    "1-July-2025",
			wantDate: "2025-07-01",
			wantErr:  false,
		},
		{
			name:     "July-25-2025",
			input:    "July-25-2025",
			wantDate: "2025-07-25",
			wantErr:  false,
		},
		{
			name:     "July 10 2025",
			input:    "July 10 2025",
			wantDate: "2025-07-10",
			wantErr:  false,
		},
		{
			name:     "10 July 2025",
			input:    "10 July 2025",
			wantDate: "2025-07-10",
			wantErr:  false,
		},
		{
			name:     "31-December-2025",
			input:    "31-December-2025",
			wantDate: "2025-12-31",
			wantErr:  false,
		},
		{
			name:     "2025 July 10",
			input:    "2025 July 10",
			wantDate: "2025-07-10",
			wantErr:  false,
		},

		// Various month names
		{
			name:     "January full name",
			input:    "January 2025",
			wantDate: "2025-01-01",
			wantErr:  false,
		},
		{
			name:     "February abbreviated",
			input:    "Feb 2025",
			wantDate: "2025-02-01",
			wantErr:  false,
		},
		{
			name:     "September with Sept abbreviation",
			input:    "Sept 2025",
			wantDate: "2025-09-01",
			wantErr:  false,
		},

		// Relative dates
		{
			name:     "today",
			input:    "today",
			wantDate: time.Now().UTC().Format("2006-01-02"),
			wantErr:  false,
		},
		{
			name:     "yesterday",
			input:    "yesterday",
			wantDate: time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02"),
			wantErr:  false,
		},
		{
			name:     "Today with capital T",
			input:    "Today",
			wantDate: time.Now().UTC().Format("2006-01-02"),
			wantErr:  false,
		},
		{
			name:     "Yesterday with capital Y",
			input:    "Yesterday",
			wantDate: time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02"),
			wantErr:  false,
		},
		{
			name:     "TODAY all caps",
			input:    "TODAY",
			wantDate: time.Now().UTC().Format("2006-01-02"),
			wantErr:  false,
		},
		{
			name:     "YESTERDAY all caps",
			input:    "YESTERDAY",
			wantDate: time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02"),
			wantErr:  false,
		},
		{
			name:     "tomorrow",
			input:    "tomorrow",
			wantDate: time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02"),
			wantErr:  false,
		},
		{
			name:     "5 days ago",
			input:    "5 days ago",
			wantDate: time.Now().UTC().AddDate(0, 0, -5).Format("2006-01-02"),
			wantErr:  false,
		},
		{
			name:     "1 day ago",
			input:    "1 day ago",
			wantDate: time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02"),
			wantErr:  false,
		},

		// Edge cases
		{
			name:     "Whitespace trimming",
			input:    "  July 2025  ",
			wantDate: "2025-07-01",
			wantErr:  false,
		},
		{
			name:     "Invalid month name",
			input:    "Jully 2025",
			wantDate: "",
			wantErr:  true,
		},
		{
			name:     "Invalid date format",
			input:    "2025-13-01",
			wantDate: "",
			wantErr:  true,
		},
		{
			name:     "Invalid day for month",
			input:    "31-February-2025",
			wantDate: "",
			wantErr:  true,
		},
		{
			name:     "Empty string",
			input:    "",
			wantDate: "",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, gotDate, err := parseFlexibleDate(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseFlexibleDate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && gotDate != tt.wantDate {
				t.Errorf("parseFlexibleDate() gotDate = %v, want %v", gotDate, tt.wantDate)
			}
		})
	}
}

func TestUnitBuildDateFiltersUnit(t *testing.T) {
	tests := []struct {
		name    string
		before  string
		after   string
		on      string
		during  string
		want    map[string]string
		wantErr bool
	}{
		{
			name:    "On with flexible format July 2025",
			before:  "",
			after:   "",
			on:      "July 2025",
			during:  "",
			want:    map[string]string{"on": "2025-07-01"},
			wantErr: false,
		},
		{
			name:    "Before and After with flexible formats",
			before:  "December 2025",
			after:   "January 2025",
			on:      "",
			during:  "",
			want:    map[string]string{"before": "2025-12-01", "after": "2025-01-01"},
			wantErr: false,
		},
		{
			name:    "During with day format",
			before:  "",
			after:   "",
			on:      "",
			during:  "15-July-2025",
			want:    map[string]string{"during": "2025-07-15"},
			wantErr: false,
		},
		{
			name:    "Error: on with other filters",
			before:  "2025-12-01",
			after:   "",
			on:      "July 2025",
			during:  "",
			want:    nil,
			wantErr: true,
		},
		{
			name:    "Error: during with before",
			before:  "2025-12-01",
			after:   "",
			on:      "",
			during:  "July 2025",
			want:    nil,
			wantErr: true,
		},
		{
			name:    "Error: after date is after before date",
			before:  "January 2025",
			after:   "December 2025",
			on:      "",
			during:  "",
			want:    nil,
			wantErr: true,
		},
		{
			name:    "Valid: complex date formats",
			before:  "31-December-2025",
			after:   "1-January-2025",
			on:      "",
			during:  "",
			want:    map[string]string{"before": "2025-12-31", "after": "2025-01-01"},
			wantErr: false,
		},
		{
			name:    "Error: invalid date format",
			before:  "",
			after:   "",
			on:      "Jully 2025",
			during:  "",
			want:    nil,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildDateFilters(tt.before, tt.after, tt.on, tt.during)
			if (err != nil) != tt.wantErr {
				t.Errorf("buildDateFilters() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				if len(got) != len(tt.want) {
					t.Errorf("buildDateFilters() got map length = %v, want %v", len(got), len(tt.want))
					return
				}
				for k, v := range tt.want {
					if got[k] != v {
						t.Errorf("buildDateFilters() got[%s] = %v, want %v", k, got[k], v)
					}
				}
			}
		})
	}
}

func TestUnitLimitByExpression_Valid(t *testing.T) {
	now := time.Now()

	oneMonthAgo := now.AddDate(0, -1, 0)
	twoMonthsAgo := now.AddDate(0, -2, 0)

	oneMonthSpan := int64(now.Sub(oneMonthAgo).Seconds())
	twoMonthSpan := int64(now.Sub(twoMonthsAgo).Seconds())

	const tolerance = 86400

	tests := []struct {
		name    string
		input   string
		minSecs int64 // inclusive
		maxSecs int64 // exclusive
	}{
		{"1 day", "", 0, 86400}, // default case with no input test
		{"1 day", "1d", 0, 86400},
		{"2 days", "2d", 86400, 172800},
		{"1 week", "1w", 6 * 86400, 7 * 86400},
		{"2 weeks", "2w", 13 * 86400, 14 * 86400},
		{"1 month", "1m", oneMonthSpan - tolerance, oneMonthSpan + tolerance},
		{"2 months", "2m", twoMonthSpan - tolerance, twoMonthSpan + tolerance},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			slackLimit, oldestStr, latestStr, err := limitByExpression(tt.input, defaultConversationsExpressionLimit)
			if err != nil {
				t.Fatalf("expected no error for %q, got %v", tt.input, err)
			}
			if slackLimit != 100 {
				t.Errorf("expected slackLimit=100 for %q, got %d", tt.input, slackLimit)
			}

			// Parse the "1234567890.000000" format back to an integer
			o, err := strconv.ParseInt(strings.TrimSuffix(oldestStr, ".000000"), 10, 64)
			if err != nil {
				t.Fatalf("invalid oldest timestamp %q: %v", oldestStr, err)
			}
			l, err := strconv.ParseInt(strings.TrimSuffix(latestStr, ".000000"), 10, 64)
			if err != nil {
				t.Fatalf("invalid latest timestamp %q: %v", latestStr, err)
			}

			if l <= o {
				t.Errorf("for %q expected latest(%d) > oldest(%d)", tt.input, l, o)
			}
			diff := l - o
			if diff < tt.minSecs || diff >= tt.maxSecs {
				t.Errorf(
					"for %q expected span in [%d, %d), got %d",
					tt.input, tt.minSecs, tt.maxSecs, diff,
				)
			}
		})
	}
}

func TestUnitLimitByExpression_Invalid(t *testing.T) {
	invalid := []string{
		"d",   // too short
		"0d",  // zero
		"-1d", // negative
		"1x",  // bad suffix
		"1",   // missing suffix
		"01",  // no suffix + zero value
	}

	for _, input := range invalid {
		t.Run(input, func(t *testing.T) {
			_, _, _, err := limitByExpression(input, defaultConversationsExpressionLimit)
			if err == nil {
				t.Errorf("expected error for %q, got nil", input)
			}
		})
	}
}

func TestUnitIsChannelAllowedForConfig(t *testing.T) {
	tests := []struct {
		name    string
		channel string
		config  string
		want    bool
	}{
		// Allow all cases
		{"empty config allows all", "C123", "", true},
		{"true allows all", "C123", "true", true},
		{"1 allows all", "C123", "1", true},

		// Allowlist (whitelist) cases
		{"allowlist - channel in list", "C123", "C123,C456", true},
		{"allowlist - second channel in list", "C456", "C123,C456", true},
		{"allowlist - channel NOT in list", "C789", "C123,C456", false},
		{"allowlist - with spaces", "C123", " C123 , C456 ", true},

		// Blocklist cases
		{"blocklist - channel in list", "C123", "!C123,!C456", false},
		{"blocklist - second channel in list", "C456", "!C123,!C456", false},
		{"blocklist - channel NOT in list", "C789", "!C123,!C456", true},
		{"blocklist - with spaces", "C123", " !C123 , !C456 ", false},

		// Single item cases
		{"single allowlist - match", "C123", "C123", true},
		{"single allowlist - no match", "C456", "C123", false},
		{"single blocklist - match", "C123", "!C123", false},
		{"single blocklist - no match", "C456", "!C123", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isChannelAllowedForConfig(tt.channel, tt.config)
			if got != tt.want {
				t.Errorf("isChannelAllowedForConfig(%q, %q) = %v, want %v",
					tt.channel, tt.config, got, tt.want)
			}
		})
	}
}

func TestUnitIsSlackUserIDPrefix(t *testing.T) {
	tests := []struct {
		name string
		s    string
		want bool
	}{
		{"U prefix", "U0123ABCD", true},
		{"W prefix", "W0123ABCD", true},
		{"plain name not ID", "alice", false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isSlackUserIDPrefix(tt.s)
			if got != tt.want {
				t.Errorf("isSlackUserIDPrefix(%q) = %v, want %v", tt.s, got, tt.want)
			}
		})
	}
}

func TestUnitBuildMessageContentOptions(t *testing.T) {
	sectionBlock := slack.NewSectionBlock(
		slack.NewTextBlockObject(slack.MarkdownType, "block text", false, false),
		nil,
		nil,
	)

	tests := []struct {
		name                    string
		text                    string
		contentType             string
		blocks                  []slack.Block
		clearBlocksWhenTextOnly bool
		wantText                string
		wantMrkdwn              string
		wantBlocks              string
		wantErr                 bool
	}{
		{
			name:        "text/markdown converts to mrkdwn and keeps line breaks",
			text:        "Вчера:\n– Пункт ([CD-1](https://jira.cian.tech/browse/CD-1))\n\nСегодня:\n– **План**",
			contentType: "text/markdown",
			wantText:    "Вчера:\n– Пункт (<https://jira.cian.tech/browse/CD-1|CD-1>)\n\nСегодня:\n– *План*",
		},
		{
			name:        "text/mrkdwn passes raw Slack mrkdwn untouched",
			text:        "*жирный* и _курсив_\n<https://example.com|link>",
			contentType: "text/mrkdwn",
			wantText:    "*жирный* и _курсив_\n<https://example.com|link>",
		},
		{
			name:        "text/plain disables markdown",
			text:        "raw **text**",
			contentType: "text/plain",
			wantText:    "raw **text**",
			wantMrkdwn:  "false",
		},
		{
			name:        "blocks provided with fallback text",
			text:        "fallback",
			contentType: "text/markdown",
			blocks:      []slack.Block{sectionBlock},
			wantText:    "fallback",
			wantBlocks:  `[{"type":"section","text":{"type":"mrkdwn","text":"block text"}}]`,
		},
		{
			name:                    "clearBlocksWhenTextOnly sends empty blocks array for chat.update",
			text:                    "updated **text**",
			contentType:             "text/markdown",
			clearBlocksWhenTextOnly: true,
			wantText:                "updated *text*",
			wantBlocks:              "[]",
		},
		{
			name:        "invalid content_type errors",
			text:        "hi",
			contentType: "text/html",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, err := buildMessageContentOptions(tt.text, tt.contentType, tt.blocks, tt.clearBlocksWhenTextOnly)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			_, values, err := slack.UnsafeApplyMsgOptions("xoxb-test", "C123", "https://slack.com/api/", opts...)
			require.NoError(t, err)
			assert.Equal(t, tt.wantText, values.Get("text"))
			assert.Equal(t, tt.wantMrkdwn, values.Get("mrkdwn"))
			if tt.wantBlocks != "" {
				assert.JSONEq(t, tt.wantBlocks, values.Get("blocks"))
			} else {
				assert.Empty(t, values.Get("blocks"))
			}
		})
	}
}

func TestUnitParseParamsToolUpdateMessage(t *testing.T) {
	ch := &ConversationsHandler{logger: zap.NewNop()}
	newReq := func(args map[string]any) mcp.CallToolRequest {
		var req mcp.CallToolRequest
		req.Params.Arguments = args
		return req
	}

	t.Run("disabled when env var missing and not in enabled tools", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "")
		t.Setenv("SLACK_MCP_ENABLED_TOOLS", "")
		_, err := ch.parseParamsToolUpdateMessage(context.Background(), newReq(map[string]any{
			"channel_id": "C123",
			"ts":         "1796215118.915379",
			"text":       "hello",
		}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conversations_update_message")
	})

	t.Run("enabled via SLACK_MCP_ENABLED_TOOLS", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "")
		t.Setenv("SLACK_MCP_ENABLED_TOOLS", "conversations_update_message")
		params, err := ch.parseParamsToolUpdateMessage(context.Background(), newReq(map[string]any{
			"channel_id": "C123",
			"ts":         "1796215118.915379",
			"text":       "hello",
		}))
		require.NoError(t, err)
		assert.Equal(t, "C123", params.channel)
		assert.Equal(t, "1796215118.915379", params.ts)
		assert.Equal(t, "text/markdown", params.contentType)
	})

	t.Run("channel policy restricts target channel", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "C111")
		t.Setenv("SLACK_MCP_ENABLED_TOOLS", "")
		_, err := ch.parseParamsToolUpdateMessage(context.Background(), newReq(map[string]any{
			"channel_id": "C222",
			"ts":         "1796215118.915379",
			"text":       "hello",
		}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not allowed")
	})

	t.Run("missing or invalid ts fails", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "true")
		for _, ts := range []any{"", "1796215118"} {
			_, err := ch.parseParamsToolUpdateMessage(context.Background(), newReq(map[string]any{
				"channel_id": "C123",
				"ts":         ts,
				"text":       "hello",
			}))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "ts must be a valid timestamp")
		}
	})

	t.Run("accepts text/mrkdwn and validates invalid content_type", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "true")
		params, err := ch.parseParamsToolUpdateMessage(context.Background(), newReq(map[string]any{
			"channel_id":   "C123",
			"ts":           "1796215118.915379",
			"text":         "*bold*",
			"content_type": "text/mrkdwn",
		}))
		require.NoError(t, err)
		assert.Equal(t, "text/mrkdwn", params.contentType)

		_, err = ch.parseParamsToolUpdateMessage(context.Background(), newReq(map[string]any{
			"channel_id":   "C123",
			"ts":           "1796215118.915379",
			"text":         "hi",
			"content_type": "text/html",
		}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "content_type")
	})
}

type unitMockSlackClient struct {
	provider.SlackAPI
	mu            sync.Mutex
	convCalls     [][]string
	getConvs      func(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error)
	postMessage   func(ctx context.Context, channel string, options ...slack.MsgOption) (string, string, error)
	updateMessage func(ctx context.Context, channelID, timestamp string, options ...slack.MsgOption) (string, string, string, error)
	usersSearch   func(ctx context.Context, query string, count int) ([]slack.User, error)
	getFileInfo   func(ctx context.Context, fileID string, count, page int) (*slack.File, []slack.Comment, *slack.Paging, error)
	getFile       func(ctx context.Context, downloadURL string, writer io.Writer) error
}

func (m *unitMockSlackClient) GetConversationsContext(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
	m.mu.Lock()
	var typesCopy []string
	if params != nil {
		typesCopy = append([]string(nil), params.Types...)
	}
	m.convCalls = append(m.convCalls, typesCopy)
	fn := m.getConvs
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, params)
	}
	return nil, "", nil
}

func (m *unitMockSlackClient) PostMessageContext(ctx context.Context, channel string, options ...slack.MsgOption) (string, string, error) {
	if m.postMessage != nil {
		return m.postMessage(ctx, channel, options...)
	}
	return channel, "1796383324.661939", nil
}

func (m *unitMockSlackClient) UpdateMessageContext(ctx context.Context, channelID, timestamp string, options ...slack.MsgOption) (string, string, string, error) {
	if m.updateMessage != nil {
		return m.updateMessage(ctx, channelID, timestamp, options...)
	}
	return channelID, timestamp, "", nil
}

func (m *unitMockSlackClient) UsersSearch(ctx context.Context, query string, count int) ([]slack.User, error) {
	if m.usersSearch != nil {
		return m.usersSearch(ctx, query, count)
	}
	return nil, nil
}

func (m *unitMockSlackClient) GetFileInfoContext(ctx context.Context, fileID string, count, page int) (*slack.File, []slack.Comment, *slack.Paging, error) {
	if m.getFileInfo != nil {
		return m.getFileInfo(ctx, fileID, count, page)
	}
	return nil, nil, nil, errors.New("not implemented")
}

func (m *unitMockSlackClient) GetFileContext(ctx context.Context, downloadURL string, writer io.Writer) error {
	if m.getFile != nil {
		return m.getFile(ctx, downloadURL, writer)
	}
	return errors.New("not implemented")
}

func TestUnitResolveChannelID_IMUsesRefreshIMChannels(t *testing.T) {
	users := &provider.UsersCache{
		Users:    map[string]slack.User{"U04A6": {ID: "U04A6", Name: "a.cherenkov", RealName: "Artyom"}},
		UsersInv: map[string]string{"a.cherenkov": "U04A6"},
	}
	channels := &provider.ChannelsCache{
		Channels:    map[string]provider.Channel{"C123": {ID: "C123", Name: "#general"}},
		ChannelsInv: map[string]string{"#general": "C123"},
	}
	client := &unitMockSlackClient{
		getConvs: func(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
			return []slack.Channel{
				{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "D04A6", IsIM: true, User: "U04A6"}}},
			}, "", nil
		},
	}

	ap := provider.NewTestProvider(client, zap.NewNop(), users, channels, "", 0)
	ch := NewConversationsHandler(ap, zap.NewNop())

	got, err := ch.resolveChannelID(context.Background(), "@a.cherenkov")
	require.NoError(t, err)
	assert.Equal(t, "D04A6", got)

	client.mu.Lock()
	defer client.mu.Unlock()
	require.Len(t, client.convCalls, 1)
	assert.Equal(t, []string{"im"}, client.convCalls[0])
}

func TestUnitResolveChannelID_NamedChannelTimeoutTriggersErrorAndHint(t *testing.T) {
	origTimeout := channelRefreshTimeout
	channelRefreshTimeout = 30 * time.Millisecond
	t.Cleanup(func() { channelRefreshTimeout = origTimeout })

	var calls atomic.Int32
	bgTriggered := make(chan struct{})
	client := &unitMockSlackClient{
		getConvs: func(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
			if calls.Add(1) == 1 {
				<-ctx.Done()
				return nil, "", ctx.Err()
			}
			close(bgTriggered)
			return nil, "", errors.New("stop background refresh")
		},
	}

	ap := provider.NewTestProvider(client, zap.NewNop(), nil, nil, "", 0)
	ch := NewConversationsHandler(ap, zap.NewNop())

	_, err := ch.resolveChannelID(context.Background(), "#missing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out")
	assert.Contains(t, err.Error(), "channel ID")

	select {
	case <-bgTriggered:
	case <-time.After(1 * time.Second):
		t.Fatal("expected background full refresh to be triggered after timeout")
	}
}

func TestUnitMessageHandlers_CanceledContextSkipsSlackWrite(t *testing.T) {
	t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "true")

	var postCalled, updateCalled atomic.Bool
	client := &unitMockSlackClient{
		postMessage: func(ctx context.Context, channel string, options ...slack.MsgOption) (string, string, error) {
			postCalled.Store(true)
			return channel, "1.2", nil
		},
		updateMessage: func(ctx context.Context, channelID, timestamp string, options ...slack.MsgOption) (string, string, string, error) {
			updateCalled.Store(true)
			return channelID, timestamp, "", nil
		},
	}

	ap := provider.NewTestProvider(client, zap.NewNop(), nil, nil, "", 0)
	ch := NewConversationsHandler(ap, zap.NewNop())

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	var addReq mcp.CallToolRequest
	addReq.Params.Arguments = map[string]any{
		"channel_id": "C123",
		"text":       "hello",
	}
	_, err := ch.ConversationsAddMessageHandler(canceledCtx, addReq)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, postCalled.Load(), "PostMessageContext must not run when ctx is already canceled")

	var updReq mcp.CallToolRequest
	updReq.Params.Arguments = map[string]any{
		"channel_id": "C123",
		"ts":         "1796215118.915379",
		"text":       "updated",
	}
	_, err = ch.ConversationsUpdateMessageHandler(canceledCtx, updReq)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, updateCalled.Load(), "UpdateMessageContext must not run when ctx is already canceled")
}

func TestUnitUsersSearchHandler_PopulatesDMChannelIDFromIMRefresh(t *testing.T) {
	users := &provider.UsersCache{
		Users:    map[string]slack.User{"U1": {ID: "U1", Name: "alice", RealName: "Alice"}},
		UsersInv: map[string]string{"alice": "U1"},
	}
	channels := &provider.ChannelsCache{
		Channels:    map[string]provider.Channel{"C1": {ID: "C1", Name: "#general"}},
		ChannelsInv: map[string]string{"#general": "C1"},
	}
	client := &unitMockSlackClient{
		usersSearch: func(ctx context.Context, query string, count int) ([]slack.User, error) {
			return []slack.User{{ID: "U1", Name: "alice", RealName: "Alice"}}, nil
		},
		getConvs: func(ctx context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
			return []slack.Channel{
				{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "D1", IsIM: true, User: "U1"}}},
			}, "", nil
		},
	}

	ap := provider.NewTestProvider(client, zap.NewNop(), users, channels, "", 0)
	ch := NewConversationsHandler(ap, zap.NewNop())

	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"query": "alice"}

	res, err := ch.UsersSearchHandler(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	txt, ok := res.Content[0].(mcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, txt.Text, "D1")

	client.mu.Lock()
	defer client.mu.Unlock()
	require.Len(t, client.convCalls, 1)
	assert.Equal(t, []string{"im"}, client.convCalls[0])
}

func TestUnitFilesGetHandler_ImageHTMLAndSizeGuard(t *testing.T) {
	t.Setenv("SLACK_MCP_ATTACHMENT_TOOL", "true")

	newReq := func(fileID string) mcp.CallToolRequest {
		var req mcp.CallToolRequest
		req.Params.Arguments = map[string]any{"file_id": fileID}
		return req
	}

	t.Run("valid image returns MCP ImageContent", func(t *testing.T) {
		pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-payload")
		client := &unitMockSlackClient{
			getFileInfo: func(ctx context.Context, fileID string, count, page int) (*slack.File, []slack.Comment, *slack.Paging, error) {
				return &slack.File{
					ID:                 fileID,
					Name:               "shot.png",
					Mimetype:           "image/png",
					Size:               len(pngBytes),
					URLPrivateDownload: "https://files.slack.com/shot.png",
				}, nil, nil, nil
			},
			getFile: func(ctx context.Context, downloadURL string, writer io.Writer) error {
				_, err := writer.Write(pngBytes)
				return err
			},
		}

		ap := provider.NewTestProvider(client, zap.NewNop(), nil, nil, "", 0)
		ch := NewConversationsHandler(ap, zap.NewNop())

		res, err := ch.FilesGetHandler(context.Background(), newReq("F1"))
		require.NoError(t, err)
		require.Len(t, res.Content, 2)
		txt, ok := res.Content[0].(mcp.TextContent)
		require.True(t, ok, "expected TextContent metadata as first item")
		assert.Contains(t, txt.Text, `"file_id":"F1"`)
		img, ok := res.Content[1].(mcp.ImageContent)
		require.True(t, ok, "expected ImageContent as second item")
		assert.Equal(t, "image/png", img.MIMEType)
		assert.NotEmpty(t, img.Data)
	})

	t.Run("HTML login page returned for image mimetype fails", func(t *testing.T) {
		client := &unitMockSlackClient{
			getFileInfo: func(ctx context.Context, fileID string, count, page int) (*slack.File, []slack.Comment, *slack.Paging, error) {
				return &slack.File{
					ID:                 fileID,
					Name:               "shot.png",
					Mimetype:           "image/png",
					Size:               40,
					URLPrivateDownload: "https://files.slack.com/shot.png",
				}, nil, nil, nil
			},
			getFile: func(ctx context.Context, downloadURL string, writer io.Writer) error {
				_, err := writer.Write([]byte("  \n<!DOCTYPE html><html><body>Sign in</body></html>"))
				return err
			},
		}

		ap := provider.NewTestProvider(client, zap.NewNop(), nil, nil, "", 0)
		ch := NewConversationsHandler(ap, zap.NewNop())

		_, err := ch.FilesGetHandler(context.Background(), newReq("F2"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HTML page")
	})

	t.Run("stream exceeding maxFileSizeBytes fails even when metadata Size is 0", func(t *testing.T) {
		client := &unitMockSlackClient{
			getFileInfo: func(ctx context.Context, fileID string, count, page int) (*slack.File, []slack.Comment, *slack.Paging, error) {
				return &slack.File{
					ID:                 fileID,
					Name:               "huge.txt",
					Mimetype:           "text/plain",
					Size:               0,
					URLPrivateDownload: "https://files.slack.com/huge.txt",
				}, nil, nil, nil
			},
			getFile: func(ctx context.Context, downloadURL string, writer io.Writer) error {
				oversized := bytes.Repeat([]byte("a"), maxFileSizeBytes+1)
				_, err := writer.Write(oversized)
				return err
			},
		}

		ap := provider.NewTestProvider(client, zap.NewNop(), nil, nil, "", 0)
		ch := NewConversationsHandler(ap, zap.NewNop())

		_, err := ch.FilesGetHandler(context.Background(), newReq("F3"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum allowed size")
	})
}
