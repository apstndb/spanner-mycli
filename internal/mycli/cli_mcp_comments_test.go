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

	"github.com/apstndb/spanner-mycli/enums"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newMCPHandlerTestCLI(t *testing.T) (*Cli, *Session) {
	t.Helper()
	session := newDetachedTestSession(io.Discard)
	session.systemVariables.ensureRegistry()
	t.Cleanup(session.Close)
	cli := &Cli{
		SessionHandler:  NewSessionHandler(session),
		SystemVariables: session.systemVariables,
	}
	return cli, session
}

func callMCPExecuteStatement(t *testing.T, cli *Cli, statement string) *mcp.CallToolResult {
	t.Helper()
	result, _, err := executeStatementHandler(cli)(t.Context(), nil, ExecuteStatementArgs{Statement: statement})
	if err != nil {
		t.Fatalf("protocol error for %q: %v", statement, err)
	}
	if result == nil {
		t.Fatalf("nil tool result for %q", statement)
	}
	return result
}

func TestMCPExecuteStatementComments(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "uncommented",
			sql:  "SET OPTIMIZER_VERSION = 'latest';",
			want: "latest",
		},
		{
			name: "trailing line comment after delimiter",
			sql:  "SET OPTIMIZER_VERSION = 'latest'; -- reason",
			want: "latest",
		},
		{
			name: "leading block comment",
			sql:  "/* reason */ SET OPTIMIZER_VERSION = 'latest';",
			want: "latest",
		},
		{
			name: "leading and trailing comments",
			sql:  "/* reason */ SET OPTIMIZER_VERSION = 'latest'; -- reason",
			want: "latest",
		},
		{
			name: "trailing line comment without delimiter",
			sql:  "SET OPTIMIZER_VERSION = 'latest' -- reason",
			want: "latest",
		},
		{
			name: "semicolon and comment text inside quoted literal",
			sql:  `SET OPTIMIZER_VERSION = 'a;b--c/*d*/'; -- reason`,
			want: "a;b--c/*d*/",
		},
		{
			name: "double quoted literal",
			sql:  `SET OPTIMIZER_VERSION = "a;b--c"; -- reason`,
			want: "a;b--c",
		},
		{
			name: "escaped quote inside literal",
			sql:  `SET OPTIMIZER_VERSION = 'it\'s; -- not a comment'; -- reason`,
			want: "it's; -- not a comment",
		},
		{
			name: "raw literal",
			sql:  `SET OPTIMIZER_VERSION = r'a;b--c'; -- reason`,
			want: "a;b--c",
		},
		{
			name: "triple quoted literal",
			sql:  `SET OPTIMIZER_VERSION = '''a;b--c'''; -- reason`,
			want: "a;b--c",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cli, session := newMCPHandlerTestCLI(t)
			result := callMCPExecuteStatement(t, cli, tt.sql)
			text := mcpResultText(t, result)
			if result.IsError {
				t.Fatalf("MCP failed: %q", text)
			}
			if got := mustGetVar(t, session, "OPTIMIZER_VERSION"); got != tt.want {
				t.Errorf("OPTIMIZER_VERSION = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMCPExecuteStatementCommentsClientSideDispatch(t *testing.T) {
	t.Parallel()

	t.Run("enum valued SET", func(t *testing.T) {
		t.Parallel()
		cli, session := newMCPHandlerTestCLI(t)
		result := callMCPExecuteStatement(t, cli, "SET CLI_FORMAT = 'TABLE'; -- reason")
		if result.IsError {
			t.Fatalf("MCP failed: %q", mcpResultText(t, result))
		}
		if got := session.systemVariables.Display.CLIFormat; got != enums.DisplayModeTable {
			t.Errorf("CLI_FORMAT = %v, want %v", got, enums.DisplayModeTable)
		}
	})

	for _, sql := range []string{
		"HELP; -- reason",
		"/* reason */ HELP;",
		"/* reason */ HELP; -- reason",
	} {
		t.Run("HELP "+sql, func(t *testing.T) {
			t.Parallel()
			cli, _ := newMCPHandlerTestCLI(t)
			result := callMCPExecuteStatement(t, cli, sql)
			text := mcpResultText(t, result)
			if result.IsError {
				t.Fatalf("MCP failed: %q", text)
			}
			if strings.TrimSpace(text) == "" {
				t.Error("HELP produced empty output")
			}
		})
	}
}

func TestMCPExecuteStatementRejectsEmptyOrMultipleStatements(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		sql  string
	}{
		{name: "empty", sql: ""},
		{name: "whitespace only", sql: " \n\t "},
		{name: "line comment only", sql: "-- just a comment"},
		{name: "block comment only", sql: "/* just a comment */"},
		{name: "hash comment only", sql: "# just a comment"},
		{name: "commented empty statement", sql: "-- comment\n;"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cli, _ := newMCPHandlerTestCLI(t)
			result := callMCPExecuteStatement(t, cli, tt.sql)
			text := mcpResultText(t, result)
			if !result.IsError {
				t.Fatalf("MCP accepted %q; result=%q", tt.sql, text)
			}
			if !strings.HasPrefix(text, "ERROR:") {
				t.Errorf("tool text = %q, want ERROR: prefix", text)
			}
		})
	}

	t.Run("multiple statements have no side effects", func(t *testing.T) {
		t.Parallel()
		cli, session := newMCPHandlerTestCLI(t)
		beforeOptimizer := mustGetVar(t, session, "OPTIMIZER_VERSION")

		result := callMCPExecuteStatement(t, cli, "SET OPTIMIZER_VERSION = 'first'; SET CLI_FORMAT = 'TABLE';")
		text := mcpResultText(t, result)
		if !result.IsError {
			t.Fatalf("MCP accepted multiple statements; result=%q", text)
		}
		if !strings.HasPrefix(text, "ERROR:") {
			t.Errorf("tool text = %q, want ERROR: prefix", text)
		}
		if got := mustGetVar(t, session, "OPTIMIZER_VERSION"); got != beforeOptimizer {
			t.Errorf("OPTIMIZER_VERSION mutated to %q before rejecting multiple statements", got)
		}
		if got := session.systemVariables.Display.CLIFormat; got != enums.DisplayModeCSV {
			t.Errorf("CLI_FORMAT mutated to %v before rejecting multiple statements", got)
		}
	})

	t.Run("multiple statements with comment-only trailing text", func(t *testing.T) {
		t.Parallel()
		cli, session := newMCPHandlerTestCLI(t)
		beforeOptimizer := mustGetVar(t, session, "OPTIMIZER_VERSION")

		result := callMCPExecuteStatement(t, cli, "SET OPTIMIZER_VERSION = 'first'; SET OPTIMIZER_VERSION = 'second'; -- reason")
		text := mcpResultText(t, result)
		if !result.IsError {
			t.Fatalf("MCP accepted multiple statements; result=%q", text)
		}
		if got := mustGetVar(t, session, "OPTIMIZER_VERSION"); got != beforeOptimizer {
			t.Errorf("OPTIMIZER_VERSION mutated to %q before rejecting multiple statements", got)
		}
	})
}
