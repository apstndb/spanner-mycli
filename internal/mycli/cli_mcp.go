//
// Copyright 2020 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//

package mycli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/apstndb/go-tabwrap"
	"github.com/apstndb/gsqlutils"
	"github.com/cloudspannerecosystem/memefish/token"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/samber/lo"
)

const mcpMaxOutputBytes = 1 << 20

func mcpOutputPreview(text string) string {
	// Truncate limits each line, so preview only the first one.
	if i := strings.IndexAny(text, "\r\n"); i >= 0 {
		text = text[:i]
	}
	return tabwrap.Truncate(text, 100, "...")
}

// secureContextRequestRe matches the raw request rather than the parsed
// statement, so malformed and commented Secure Context statements match too.
var secureContextRequestRe = regexp.MustCompile(`(?is)\bSECURE\b.*\bCONTEXT\b`)

// mcpLogText returns text for the debug log. Requests that mention Secure
// Context can carry its values in the statement, output, or error.
func mcpLogText(statement, text string) string {
	if secureContextRequestRe.MatchString(statement) {
		return "(omitted: Secure Context)"
	}
	return text
}

// ExecuteStatementArgs represents the arguments for the execute_statement tool
type ExecuteStatementArgs struct {
	Statement string `json:"statement" jsonschema:"Valid spanner-mycli statement to execute"`
}

type mcpOutputCapture struct {
	limit     int
	builder   strings.Builder
	truncated bool
}

func newMCPOutputCapture(limit int) *mcpOutputCapture {
	if limit < 0 {
		limit = 0
	}
	return &mcpOutputCapture{limit: limit}
}

func (c *mcpOutputCapture) Write(p []byte) (int, error) {
	if c.truncated {
		return len(p), nil
	}

	if remaining := c.limit - c.builder.Len(); remaining > 0 {
		if len(p) <= remaining {
			_, _ = c.builder.Write(p)
			return len(p), nil
		}
		_, _ = c.builder.Write(p[:remaining])
	}

	c.truncated = true
	fmt.Fprintf(&c.builder, "\n\n[spanner-mycli MCP output truncated after %d bytes]\n", c.limit)
	return len(p), nil
}

func (c *mcpOutputCapture) String() string {
	return c.builder.String()
}

// mcpApplicationErrorResult is an execute_statement application failure:
// error text in Content with IsError set, and a nil protocol/handler error so
// the LLM can see the failure. Unknown tools remain SDK protocol errors.
func mcpApplicationErrorResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: text},
		},
		IsError: true,
	}
}

// parseEmbeddedSQLStatement reads only the outer command token. Lexing the
// whole request as GoogleSQL first can alter CQL strings or split scripts.
// Feature commands have unique leading keywords in the registered table.
func parseEmbeddedSQLStatement(raw string) (inputStatement, Statement, error) {
	for tok, err := range gsqlutils.NewLexerSeq("", raw) {
		if err != nil || tok.Kind == token.TokenEOF {
			break
		}
		if tok.Kind == ";" {
			continue
		}
		// Use the original byte offset so comments before the command do not
		// interfere with its anchored pattern. Keep all comments inside it.
		if tok.Kind != token.TokenIdent {
			break
		}
		whole := strings.TrimSuffix(strings.TrimSpace(raw[tok.Pos:]), ";")
		rest := whole[len(tok.Raw):]
		for _, def := range activeStatementDefs {
			if def.HandleRawMCP == nil {
				continue
			}
			// Supply the pattern's whitespace only for a comment in this
			// language. Keep the original comment and echoed command intact.
			matchText := whole
			for _, prefix := range def.MCPCommentPrefixes {
				if strings.HasPrefix(rest, prefix) {
					matchText = tok.Raw + " " + rest
					break
				}
			}
			if matches := def.Pattern.FindStringSubmatch(matchText); matches != nil {
				stmt, err := def.HandleRawMCP(namedGroups(def.Pattern, matches))
				return inputStatement{statement: whole}, stmt, err
			}
		}
		break
	}
	return inputStatement{}, nil, errStatementNotMatched
}

// selectMCPStatement accepts one executable CLI statement per request. Only
// registered embedded languages can supply their own statement boundaries.
func selectMCPStatement(cli *Cli, raw string) (inputStatement, Statement, error) {
	if input, stmt, err := parseEmbeddedSQLStatement(raw); !errors.Is(err, errStatementNotMatched) {
		return input, stmt, err
	}
	fragments, err := separateInput(raw)
	if err != nil {
		return inputStatement{}, nil, err
	}
	var input inputStatement
	count := 0
	for _, fragment := range fragments {
		if strings.TrimSpace(fragment.statementWithoutComments) != "" {
			input = fragment
			count++
		}
	}
	switch count {
	case 0:
		return inputStatement{}, nil, errors.New("no executable statement found")
	case 1:
		stmt, err := cli.parseStatement(&input)
		return input, stmt, err
	default:
		return inputStatement{}, nil, fmt.Errorf("multiple statements are not supported by MCP execute_statement (got %d executable statements)", count)
	}
}

// executeStatementHandler handles the execute_statement tool
func executeStatementHandler(cli *Cli) func(context.Context, *mcp.CallToolRequest, ExecuteStatementArgs) (*mcp.CallToolResult, any, error) {
	// Serialize parsing and execution, including local session mutations, while
	// allowing cancelled requests to leave the queue before the current call ends.
	gate := make(chan struct{}, 1)

	return func(ctx context.Context, req *mcp.CallToolRequest, params ExecuteStatementArgs) (*mcp.CallToolResult, any, error) {
		select {
		case gate <- struct{}{}:
			defer func() { <-gate }()
		case <-ctx.Done():
			return mcpApplicationErrorResult(fmt.Sprintf("ERROR: %v", ctx.Err())), nil, nil
		}
		// Cancellation and an available slot may both be ready. Do not parse or
		// execute a cancelled call merely because select chose the slot.
		if err := ctx.Err(); err != nil {
			return mcpApplicationErrorResult(fmt.Sprintf("ERROR: %v", err)), nil, nil
		}

		start := time.Now()

		// Log incoming request if debug logging is enabled
		slog.Debug("MCP request received",
			"method", "tools/call",
			"tool", "execute_statement",
			"statement", mcpLogText(params.Statement, params.Statement),
			"timestamp", start)

		// Parse the statement. Meta commands are checked before decomposition
		// because backslashes are not valid GoogleSQL lexical structure. \? reuses
		// HelpTopicStatement so it can render normally.
		if IsMetaCommand(strings.TrimSpace(params.Statement)) {
			return mcpApplicationErrorResult("ERROR: meta commands are not supported by MCP execute_statement"), nil, nil
		}
		input, stmt, err := selectMCPStatement(cli, params.Statement)
		if err != nil {
			slog.Debug("MCP request failed during parsing",
				"error", mcpLogText(params.Statement, err.Error()),
				"duration", time.Since(start))
			// Per MCP spec, return execution errors as tool output, not protocol errors.
			return mcpApplicationErrorResult(fmt.Sprintf("ERROR: %v", err)), nil, nil
		}

		if _, ok := stmt.(MetaCommandStatement); ok {
			slog.Debug("MCP request rejected meta command",
				"duration", time.Since(start))
			// Per MCP spec, return execution errors as tool output, not protocol errors.
			return mcpApplicationErrorResult("ERROR: meta commands are not supported by MCP execute_statement"), nil, nil
		}

		// Capture output without allowing one MCP call to grow memory unbounded.
		output := newMCPOutputCapture(mcpMaxOutputBytes)

		// Execute the statement with the capped capture as the output
		_, err = cli.executeStatement(ctx, stmt, false, interactiveEchoText(input.statement), output)
		if err != nil {
			slog.Debug("MCP execution failed",
				"error", mcpLogText(params.Statement, err.Error()),
				"duration", time.Since(start))
			// Per MCP spec, return execution errors as tool output, not protocol errors.
			return mcpApplicationErrorResult(fmt.Sprintf("ERROR: %v", err)), nil, nil
		}

		text := output.String()
		result := &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: text},
			},
		}

		// Log response if debug logging is enabled
		slog.Debug("MCP response sent",
			"output_length", len(text),
			"duration", time.Since(start),
			"output_preview", mcpLogText(params.Statement, mcpOutputPreview(text)))

		return result, nil, nil
	}
}

// createMCPServer creates a new MCP server with the execute_statement tool
func createMCPServer(cli *Cli) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "spanner-mycli",
		Version: getVersion(),
	}, nil)

	description := heredoc.Doc(
		`Execute a spanner-mycli statement against the configured Spanner database.

Supports:
- SQL queries: SELECT, INSERT, UPDATE, DELETE
- DDL statements: CREATE TABLE/INDEX, ALTER TABLE, DROP TABLE/INDEX
- GQL queries for graph-based data
- Client-side commands: HELP, SHOW TABLES/COLUMNS/INDEX, SET variables, USE database

Backslash meta commands are not supported by this MCP tool.

The result is returned as captured text using the active CLI output format (table by default). When displaying in Markdown, wrap the output in a code block.

Use "HELP" command to see all available statements and their syntax.`)

	tool := &mcp.Tool{
		Name:        "execute_statement",
		Description: description,
		Annotations: &mcp.ToolAnnotations{
			Title:           "Execute Spanner SQL Statement",
			ReadOnlyHint:    false,          // Can modify the database
			DestructiveHint: lo.ToPtr(true), // Can perform destructive operations
			IdempotentHint:  false,          // Repeated calls can have different effects
			OpenWorldHint:   lo.ToPtr(true), // Interacts with external entities (the database)
		},
	}

	mcp.AddTool[ExecuteStatementArgs, any](server, tool, executeStatementHandler(cli))

	return server
}

// RunMCP runs the MCP server
func (c *Cli) RunMCP(ctx context.Context) error {
	return c.runMCP(ctx, &mcp.StdioTransport{})
}

func (c *Cli) runMCP(ctx context.Context, transport mcp.Transport) error {
	// Detached mode has no database to check. A client can connect with USE.
	if !c.SessionHandler.IsDetached() {
		exists, err := c.SessionHandler.DatabaseExists(ctx)
		if err != nil {
			return err
		}

		if !exists {
			return NewExitCodeError(c.ExitOnError(fmt.Errorf("unknown database %q", c.SystemVariables.Connection.Database)))
		}
	}

	server := createMCPServer(c)

	session, err := server.Connect(ctx, transport, nil)
	if err != nil {
		return fmt.Errorf("failed to serve mcp: %w", err)
	}
	// Wait for the session to complete
	return session.Wait()
}
