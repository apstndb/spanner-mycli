// Copyright 2026 apstndb
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mycli

import (
	"io"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPOutputPreview(t *testing.T) {
	t.Parallel()
	for _, sep := range []string{"\n", "\r", "\r\n"} {
		if got := mcpOutputPreview("header" + sep + "row"); got != "header" {
			t.Errorf("preview with %q = %q, want header", sep, got)
		}
	}
	if got, want := mcpOutputPreview(strings.Repeat("x", 101)+"\nrow"), strings.Repeat("x", 97)+"..."; got != want {
		t.Errorf("preview = %q, want %q", got, want)
	}
}

func TestMCPExecuteStatementIsError(t *testing.T) {
	t.Parallel()
	session := newDetachedTestSession(io.Discard)
	client, _, err := setupMCPClientServer(t, t.Context(), session)
	if err != nil {
		t.Fatal(err)
	}

	const metaPolicyText = "ERROR: meta commands are not supported by MCP execute_statement"
	for _, tc := range []struct {
		name      string
		sql       string
		wantError bool
		wantText  string
		wantPart  string
	}{
		{name: "success HELP", sql: "HELP", wantError: false},
		{name: "success HELP KEYS", sql: "HELP KEYS", wantError: false, wantPart: "Ctrl+T"},
		{name: "parse failure", sql: "SHOW QUERY PROFILE nope", wantError: true},
		// Both a traditional meta-command and the HELP KEYS shortcut are
		// rejected by their raw input spelling.
		{name: "meta command policy", sql: `\R audit`, wantError: true, wantText: metaPolicyText},
		{name: "help shortcut meta policy", sql: `\?`, wantError: true, wantText: metaPolicyText},
		{name: "execution failure", sql: "SET CLI_FORMAT = 'not-a-format'", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "execute_statement",
				Arguments: map[string]any{"statement": tc.sql},
			})
			if err != nil {
				t.Fatalf("unexpected protocol error: %v", err)
			}
			if result == nil {
				t.Fatal("nil tool result")
			}
			text := mcpResultText(t, result)
			if result.IsError != tc.wantError {
				t.Fatalf("IsError=%v want %v; text=%q", result.IsError, tc.wantError, text)
			}
			if tc.wantText != "" {
				if text != tc.wantText {
					t.Fatalf("tool text = %q, want %q", text, tc.wantText)
				}
			}
			if tc.wantPart != "" && !strings.Contains(text, tc.wantPart) {
				t.Fatalf("tool text = %q, want substring %q", text, tc.wantPart)
			}
			if tc.wantError {
				if !strings.HasPrefix(text, "ERROR:") {
					t.Fatalf("error text %q, want ERROR: prefix", text)
				}
			} else if strings.HasPrefix(text, "ERROR:") {
				t.Fatalf("success text unexpectedly starts with ERROR: %q", text)
			}
		})
	}

	t.Run("unknown tool is protocol error", func(t *testing.T) {
		_, err := client.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "audit_nonexistent_tool",
			Arguments: map[string]any{},
		})
		if err == nil {
			t.Fatal("expected protocol error for missing tool")
		}
	})
}

func TestRunMCPDetached(t *testing.T) {
	t.Parallel()
	cli, _ := newMCPHandlerTestCLI(t)
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- cli.runMCP(t.Context(), serverTransport) }()

	client, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "execute_statement",
		Arguments: ExecuteStatementArgs{Statement: "SHOW VARIABLE CLI_VERSION"},
	})
	if err != nil || result.IsError {
		t.Errorf("CallTool: result=%v error=%v", result, err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Errorf("runMCP: %v", err)
	}
}
