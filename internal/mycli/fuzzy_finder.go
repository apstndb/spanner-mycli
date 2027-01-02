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
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/google/shlex"
	"github.com/hymkor/go-multiline-ny"
	fzf "github.com/junegunn/fzf/src"
	"github.com/nyaosorg/go-readline-ny"
	"google.golang.org/api/iterator"
)

const (
	fuzzyFetchTimeout = 10 * time.Second
	fuzzyCacheTTL     = 30 * time.Second
)

var errNoCachedPlan = errors.New("no cached query plan")

// fuzzyCacheEntry holds cached completion candidates with expiry metadata.
type fuzzyCacheEntry struct {
	candidates       []fzfItem
	expiresAt        time.Time
	session          *Session // session when cache was populated
	schemaGeneration uint64   // schema generation when cache was populated
}

// valid reports whether the cache entry is still usable for the given session.
// If checkSchema is true, the schema generation is also compared.
func (e *fuzzyCacheEntry) valid(session *Session, checkSchema bool) bool {
	if e == nil || e.session != session {
		return false
	}
	if time.Now().After(e.expiresAt) {
		return false
	}
	if checkSchema && e.schemaGeneration != session.SchemaGeneration() {
		return false
	}
	return true
}

// fzfItem represents a fuzzy finder candidate with separate display and insert texts.
// When Label is empty, Value is used for both display and insertion.
type fzfItem struct {
	Value string // inserted into buffer
	Label string // displayed/searched in fzf; empty means use Value
	// Suffix, when non-empty, overrides the completion entry's Suffix for
	// this item. Used when one candidate list mixes insertion shapes (e.g.
	// SET completion: variables insert "<name> = " but PARAM inserts "PARAM ").
	Suffix string
}

// toFzfItems converts a plain string slice to fzfItems where Value == Label.
func toFzfItems(ss []string) []fzfItem {
	items := make([]fzfItem, len(ss))
	for i, s := range ss {
		items[i] = fzfItem{Value: s}
	}
	return items
}

// fuzzyFinderCommand implements readline.Command for the fuzzy finder feature.
// It detects the current input context and launches a fuzzy finder with
// appropriate candidates. The selected value replaces the current argument
// (completion-style behavior).
type fuzzyFinderCommand struct {
	editor *multiline.Editor
	cli    *Cli

	// Cache only database and schema-object candidates; other network-backed
	// completions (roles and operations) depend on context or change rapidly.
	cache map[fuzzyCompletionType]*fuzzyCacheEntry
}

func (f *fuzzyFinderCommand) String() string {
	return "FUZZY_FINDER"
}

// SetEditor is called by go-multiline-ny's BindKey to inject the editor reference.
func (f *fuzzyFinderCommand) SetEditor(e *multiline.Editor) {
	f.editor = e
}

func (f *fuzzyFinderCommand) Call(ctx context.Context, B *readline.Buffer) readline.Result {
	// Use text up to cursor position, not the full line buffer.
	// This ensures completion context depends on where the cursor is,
	// not what follows it (e.g., cursor in middle of "USE db ROLE admin").
	input := B.SubString(0, B.Cursor)
	result := detectFuzzyContext(input)

	// Resolve candidates (may show loading indicator for network fetches).
	candidates, err := f.resolveCandidates(ctx, result.completionType, result.context)
	if err != nil {
		slog.Debug("fuzzy finder: failed to fetch candidates", "completionType", result.completionType, "err", err)
		f.showCompletionNotice(B, completionNotice(err))
		return readline.CONTINUE
	}
	if len(candidates) == 0 {
		f.showCompletionNotice(B, completionNotice(nil))
		return readline.CONTINUE
	}

	// Terminal handoff: move cursor below editor, run fzf, then restore
	rewind := f.editor.GotoEndLine()

	chosen, ok, outcome := runFzf(candidates, result.argPrefix, completionHeader(result.completionType), f.cli.SystemVariables.Feature.FuzzyFinderOptions)

	rewind()
	B.RepaintLastLine()

	if !ok {
		switch outcome {
		case fuzzyPickerNoMatch:
			f.showCompletionNotice(B, "No matches. Clear the search or adjust the prefix.")
		case fuzzyPickerFailed:
			f.showCompletionNotice(B, "Could not run fuzzy finder. Check CLI_FUZZY_FINDER_OPTIONS, then retry.")
		}
		return readline.CONTINUE
	}

	var selected string
	replaceEnd := len(B.Buffer)
	if result.completionType != 0 {
		// Argument completion replaces only the current token. A value, ROLE
		// clause, comment, or terminator after the cursor remains in place.
		replaceEnd = fuzzyArgumentEnd(B.SubString(B.Cursor, len(B.Buffer)), B.Cursor, result.argPrefix)
		right := B.SubString(replaceEnd, len(B.Buffer))
		selected = chosen + fuzzyCompletionSuffix(resolveCompletionSuffix(candidates, chosen, result.suffix), right)
	} else {
		// Statement name completion: insert the fixed prefix text.
		// No-arg statements (no trailing space) get a semicolon for immediate submit.
		if strings.HasSuffix(chosen, " ") {
			selected = chosen
		} else {
			selected = chosen + ";"
		}
	}

	if result.argStartPos < replaceEnd {
		B.Delete(result.argStartPos, replaceEnd-result.argStartPos)
	}
	B.Cursor = result.argStartPos
	B.InsertAndRepaint(selected)

	return readline.CONTINUE
}

// fuzzyArgumentEnd returns the end of the token under the cursor in editor
// cells. The editor uses one cell per displayed character, which may contain
// multiple Unicode code points; MojiCountInString keeps positions aligned.
func fuzzyArgumentEnd(right string, cursor int, prefix string) int {
	quote, escaped := fuzzyArgumentQuote(prefix)
	for i, r := range right {
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			switch r {
			case '\\':
				escaped = true
			case quote:
				quote = 0
			}
			continue
		}
		if r == '\'' || r == '"' || r == '`' {
			quote = r
			continue
		}
		if unicode.IsSpace(r) || strings.ContainsRune("=,;()#", r) ||
			strings.HasPrefix(right[i:], "--") || strings.HasPrefix(right[i:], "/*") {
			return cursor + readline.MojiCountInString(right[:i])
		}
	}
	return cursor + readline.MojiCountInString(right)
}

func fuzzyArgumentQuote(prefix string) (rune, bool) {
	var quote rune
	escaped := false
	for _, r := range prefix {
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			switch r {
			case '\\':
				escaped = true
			case quote:
				quote = 0
			}
		} else if r == '\'' || r == '"' || r == '`' {
			quote = r
		}
	}
	return quote, escaped
}

// Reuse an existing separator to avoid turning "SET name = value" into
// "SET name =  = value" when completion runs before the equals sign.
func fuzzyCompletionSuffix(suffix, right string) string {
	if suffix == " = " && strings.HasPrefix(fuzzySkipTrivia(right), "=") {
		return ""
	}
	if suffix == " = " && right != "" && unicode.IsSpace([]rune(right)[0]) {
		return " ="
	}
	if suffix == " " && right != "" && unicode.IsSpace([]rune(right)[0]) {
		return ""
	}
	return suffix
}

// fuzzySkipTrivia looks past SQL whitespace and comments when checking whether
// an equals sign is already present. It leaves the original text untouched.
func fuzzySkipTrivia(s string) string {
	for {
		s = strings.TrimLeftFunc(s, unicode.IsSpace)
		switch {
		case strings.HasPrefix(s, "/*"):
			end := strings.Index(s[2:], "*/")
			if end < 0 {
				return ""
			}
			s = s[end+4:]
		case strings.HasPrefix(s, "--") || strings.HasPrefix(s, "#"):
			end := strings.IndexAny(s, "\r\n")
			if end < 0 {
				return ""
			}
			s = s[end+1:]
		default:
			return s
		}
	}
}

// resolveCompletionSuffix returns the suffix to append after the chosen
// candidate: the candidate's own Suffix when set, otherwise the completion
// entry's default. Per-item suffixes let one candidate list mix insertion
// shapes (SET completion: variables take " = ", the PARAM/LOCAL keywords
// take " ").
func resolveCompletionSuffix(candidates []fzfItem, chosen, defaultSuffix string) string {
	for _, c := range candidates {
		if c.Value == chosen && c.Suffix != "" {
			return c.Suffix
		}
	}
	return defaultSuffix
}

// fuzzyContextResult holds the detected context, the argument prefix typed so far,
// and the buffer position where the argument starts.
type fuzzyContextResult struct {
	completionType fuzzyCompletionType // 0 means statement name completion (fallback)
	argPrefix      string              // partial argument already typed (used as initial fzf query)
	argStartPos    int                 // position in the current line buffer where the argument starts (in editor cells)
	context        string              // additional context from earlier capture groups (e.g., variable name for value completion)
	suffix         string              // appended after selected candidate (e.g., " = " for SET variable name)
}

// detectFuzzyContext analyzes the current editor buffer to determine
// what kind of fuzzy completion is appropriate.
// Priority: argument completion (if input matches a completable statement) > statement name completion.
func detectFuzzyContext(input string) fuzzyContextResult {
	// Try argument completion first: iterate all defs with Completion entries.
	for _, def := range activeStatementDefs {
		for _, comp := range def.Completion {
			loc := comp.PrefixPattern.FindStringSubmatchIndex(input)
			if loc == nil {
				continue
			}
			// Use the last capture group as argPrefix, earlier groups as context.
			numGroups := len(loc)/2 - 1
			lastIdx := numGroups * 2
			argPrefix := input[loc[lastIdx]:loc[lastIdx+1]]
			argStart := readline.MojiCountInString(input[:loc[lastIdx]])

			var context string
			if numGroups > 1 {
				context = input[loc[2]:loc[3]]
			}
			if comp.CompletionType == fuzzyCompleteVariable {
				words := strings.Fields(input)
				if len(words) >= 2 && strings.EqualFold(words[0], "SET") && strings.EqualFold(words[1], "LOCAL") {
					context = "LOCAL"
				}
			}

			return fuzzyContextResult{
				completionType: comp.CompletionType,
				argPrefix:      argPrefix,
				argStartPos:    argStart,
				context:        context,
				suffix:         comp.Suffix,
			}
		}
	}

	// Fallback: statement name completion.
	// argPrefix is the trimmed input; argStartPos is after leading spaces.
	trimmed := strings.TrimLeftFunc(input, unicode.IsSpace)
	leadingSpaces := readline.MojiCountInString(input) - readline.MojiCountInString(trimmed)
	return fuzzyContextResult{
		completionType: 0, // statement name completion
		argPrefix:      trimmed,
		argStartPos:    leadingSpaces,
	}
}

// completionHeader returns a header string for the fzf UI based on completion type.
func completionHeader(ct fuzzyCompletionType) string {
	switch ct {
	case fuzzyCompleteDatabase:
		return "Databases"
	case fuzzyCompleteVariable:
		return "System Variables"
	case fuzzyCompleteTable:
		return "Tables"
	case fuzzyCompleteVariableValue:
		return "Variable Values"
	case fuzzyCompleteRole:
		return "Database Roles"
	case fuzzyCompleteOperation:
		return "Operations"
	case fuzzyCompleteView:
		return "Views"
	case fuzzyCompleteIndex:
		return "Indexes"
	case fuzzyCompleteChangeStream:
		return "Change Streams"
	case fuzzyCompleteSequence:
		return "Sequences"
	case fuzzyCompleteModel:
		return "Models"
	case fuzzyCompleteSchema:
		return "Schemas"
	case fuzzyCompleteParam:
		return "Query Parameters"
	case fuzzyCompleteSetTarget:
		return "System Variables / PARAM"
	case fuzzyCompletePlanNode:
		return "Cached Plan Nodes"
	case fuzzyCompleteQueryProfile:
		return "Query Profiles"
	default:
		return "Statements"
	}
}

// fzfDelimiter is the separator between Value and Label in fzf input lines.
// Uses a non-printable control character (SOH) to avoid collision with actual data.
const fzfDelimiter = "\x01"

// fzfPrepared holds the output of prepareFzfOptions: the fzf arguments,
// the formatted input lines, and whether Value/Label separation is active.
type fzfPrepared struct {
	args           []string
	formattedLines []string
	hasLabels      bool
}

// prepareFzfOptions is a pure function that deterministically computes fzf arguments
// and formatted input lines from candidates. This enables unit testing without TTY.
// The header parameter affects height calculation (adds header text and separator lines).
func prepareFzfOptions(candidates []fzfItem, header string) fzfPrepared {
	// Determine if any candidate needs display/insert separation.
	hasLabels := false
	for _, c := range candidates {
		if c.Label != "" && c.Label != c.Value {
			hasLabels = true
			break
		}
	}

	// Check if any candidate label contains newlines for multiline display.
	// Also count total display lines for dynamic height calculation.
	hasMultiline := false
	totalDisplayLines := 0
	for _, c := range candidates {
		display := c.Label
		if display == "" {
			display = c.Value
		}
		lines := strings.Count(display, "\n") + 1
		if lines > 1 {
			hasMultiline = true
		}
		totalDisplayLines += lines
	}

	// For multiline items, use fixed height (shrink-to-fit ~N breaks multiline rendering).
	// For single-line items, use shrink-to-fit ~N for compact display.
	height := "~20"
	if hasMultiline {
		extra := 4 // border(2) + prompt(1) + separator(1)
		if header != "" {
			extra += 2 // header text + inline header separator
		}
		gaps := len(candidates) - 1 // --gap adds 1 line between items
		h := min(totalDisplayLines+gaps+extra, 20)
		height = fmt.Sprintf("%d", h)
	}
	fzfArgs := []string{
		"--reverse", "--no-sort",
		"--height=" + height,
		"--border=rounded",
		"--info=inline-right",
		"--select-1", "--exit-0",
		"--highlight-line", "--cycle",
	}
	if header != "" {
		fzfArgs = append(fzfArgs, "--header-border=inline")
	}
	if hasLabels {
		fzfArgs = append(fzfArgs, "--delimiter="+fzfDelimiter, "--with-nth=2..")
	}
	if hasMultiline {
		fzfArgs = append(fzfArgs, "--read0", "--multi-line", "--gap")
	}

	// Build the formatted lines.
	formattedLines := make([]string, len(candidates))
	for i, c := range candidates {
		if hasLabels {
			label := c.Label
			if label == "" {
				label = c.Value
			}
			formattedLines[i] = c.Value + fzfDelimiter + label
		} else {
			formattedLines[i] = c.Value
		}
	}

	return fzfPrepared{
		args:           fzfArgs,
		formattedLines: formattedLines,
		hasLabels:      hasLabels,
	}
}

// extractValue extracts the Value portion from a fzf output line.
// When hasLabels is true, the line format is "Value\tLabel" and we extract the Value.
// When hasLabels is false, the entire line is the Value.
func extractValue(line string, hasLabels bool) string {
	if hasLabels {
		if v, _, ok := strings.Cut(line, fzfDelimiter); ok {
			return v
		}
	}
	return line
}

type fuzzyPickerOutcome int

const (
	fuzzyPickerFailed fuzzyPickerOutcome = iota
	fuzzyPickerSelected
	fuzzyPickerNoMatch
	fuzzyPickerCancelled
)

// runFzf runs the fzf fuzzy finder with the given candidates and optional initial query.
// When candidates have separate Label and Value, fzf displays/searches the Label
// but the returned string is the Value (for insertion into the buffer).
// extraOptions is an optional string of additional fzf flags (from CLI_FUZZY_FINDER_OPTIONS)
// that are appended after built-in defaults so user options take precedence.
// Returns the selected Value and its outcome, distinguishing no match, cancellation,
// and other failures so only actionable cases are shown to the user.
func runFzf(candidates []fzfItem, query string, header string, extraOptions string) (string, bool, fuzzyPickerOutcome) {
	prepared := prepareFzfOptions(candidates, header)

	args := prepared.args
	if extraOptions != "" {
		extra, err := shlex.Split(extraOptions)
		if err != nil {
			slog.Debug("fuzzy finder: parse extra options", "err", err)
			return "", false, fuzzyPickerFailed
		}
		args = append(args, extra...)
	}

	opts, err := fzf.ParseOptions(false, args)
	if err != nil {
		slog.Debug("fuzzy finder: parse fzf options", "err", err)
		return "", false, fuzzyPickerFailed
	}
	if query != "" {
		opts.Query = query
	}
	if header != "" {
		opts.Header = []string{header}
	}
	opts.ForceTtyIn = true

	// Feed candidates via in-process Go channel.
	// NOTE: This is incompatible with --tmux, which spawns an external fzf process
	// that cannot read from a Go channel. With --tmux, the child process receives
	// no input and exits immediately (especially with --exit-0).
	inputChan := make(chan string, len(prepared.formattedLines))
	for _, line := range prepared.formattedLines {
		inputChan <- line
	}
	close(inputChan)
	opts.Input = inputChan

	var result string
	var selected bool
	opts.Printer = func(s string) {
		result = s
		selected = true
	}

	code, err := fzf.Run(opts)
	if err != nil && code != fzf.ExitInterrupt && code != fzf.ExitNoMatch {
		slog.Debug("fuzzy finder: fzf run error", "code", code, "err", err)
	}

	if selected {
		result = extractValue(result, prepared.hasLabels)
		return result, true, fuzzyPickerSelected
	}
	if code == fzf.ExitNoMatch {
		return "", false, fuzzyPickerNoMatch
	}
	if code == fzf.ExitInterrupt {
		return "", false, fuzzyPickerCancelled
	}
	return "", false, fuzzyPickerFailed
}

// runFzfFilter runs fzf in non-interactive --filter mode for testing.
// It returns all matching Values (after Value/Label extraction).
// This tests the full pipeline: formatting → fzf matching → result extraction.
func runFzfFilter(candidates []fzfItem, filter string, header string, extraOptions string) []string {
	prepared := prepareFzfOptions(candidates, header)

	args := prepared.args
	if extraOptions != "" {
		extra, err := shlex.Split(extraOptions)
		if err != nil {
			return nil
		}
		args = append(args, extra...)
	}

	// For filter mode, strip visual-only args and add --filter.
	filterArgs := make([]string, 0, len(args)+1)
	for _, arg := range args {
		// Skip args that don't apply in non-interactive filter mode.
		if strings.HasPrefix(arg, "--height") ||
			strings.HasPrefix(arg, "--border") ||
			strings.HasPrefix(arg, "--reverse") ||
			strings.HasPrefix(arg, "--info") ||
			strings.HasPrefix(arg, "--gap") ||
			strings.HasPrefix(arg, "--select-1") || strings.HasPrefix(arg, "--no-select-1") ||
			strings.HasPrefix(arg, "--exit-0") || strings.HasPrefix(arg, "--no-exit-0") ||
			strings.HasPrefix(arg, "--highlight-line") || strings.HasPrefix(arg, "--no-highlight-line") ||
			strings.HasPrefix(arg, "--cycle") || strings.HasPrefix(arg, "--no-cycle") {
			continue
		}
		filterArgs = append(filterArgs, arg)
	}
	filterArgs = append(filterArgs, "--filter="+filter)

	opts, err := fzf.ParseOptions(false, filterArgs)
	if err != nil {
		return nil
	}
	if header != "" {
		opts.Header = []string{header}
	}

	inputChan := make(chan string, len(prepared.formattedLines))
	for _, line := range prepared.formattedLines {
		inputChan <- line
	}
	close(inputChan)
	opts.Input = inputChan

	var results []string
	opts.Printer = func(s string) {
		results = append(results, extractValue(s, prepared.hasLabels))
	}

	_, _ = fzf.Run(opts)
	return results
}

// buildStatementNameItems builds fzfItem candidates from all client-side statement defs.
func buildStatementNameItems() []fzfItem {
	var items []fzfItem
	for _, def := range activeStatementDefs {
		for _, desc := range def.Descriptions {
			if desc.Syntax == "" {
				continue
			}
			insertText := extractFixedPrefix(desc.Syntax)
			items = append(items, fzfItem{
				Value: insertText,
				Label: desc.Syntax,
			})
		}
	}
	return items
}

// sqlSkeletonItems provides fuzzy completion candidates for standard SQL statements
// (SELECT, INSERT, CREATE TABLE, etc.) that are forwarded directly to Spanner
// and thus not covered by clientSideStatementDefs.
var sqlSkeletonItems = []fzfItem{
	// Query
	{Value: "SELECT ", Label: "SELECT <columns> FROM <table> WHERE <condition>"},
	{Value: "SELECT * FROM ", Label: "SELECT * FROM <table>"},
	{Value: "WITH ", Label: "WITH <cte> AS (<query>) SELECT ..."},
	// DML
	{Value: "INSERT INTO ", Label: "INSERT INTO <table> (<columns>) VALUES (<values>)"},
	{Value: "INSERT OR UPDATE INTO ", Label: "INSERT OR UPDATE INTO <table> (<columns>) VALUES (<values>)"},
	{Value: "INSERT OR IGNORE INTO ", Label: "INSERT OR IGNORE INTO <table> (<columns>) VALUES (<values>)"},
	{Value: "UPDATE ", Label: "UPDATE <table> SET <column> = <value> WHERE <condition>"},
	{Value: "DELETE FROM ", Label: "DELETE FROM <table> WHERE <condition>"},
	// DDL - Database
	{Value: "CREATE DATABASE ", Label: "CREATE DATABASE <name>"},
	{Value: "ALTER DATABASE ", Label: "ALTER DATABASE <name> SET OPTIONS (...)"},
	// DDL - Schema
	{Value: "CREATE SCHEMA ", Label: "CREATE SCHEMA <name>"},
	{Value: "DROP SCHEMA ", Label: "DROP SCHEMA <name>"},
	// DDL - Table
	{Value: "CREATE TABLE ", Label: "CREATE TABLE <name> (<columns>) PRIMARY KEY (<pk>)"},
	{Value: "CREATE TABLE IF NOT EXISTS ", Label: "CREATE TABLE IF NOT EXISTS <name> (<columns>) PRIMARY KEY (<pk>)"},
	{Value: "ALTER TABLE ", Label: "ALTER TABLE <table> ADD COLUMN <column> <type>"},
	{Value: "DROP TABLE ", Label: "DROP TABLE <table>"},
	{Value: "RENAME TABLE ", Label: "RENAME TABLE <old> TO <new>"},
	// DDL - Index
	{Value: "CREATE INDEX ", Label: "CREATE INDEX <name> ON <table> (<columns>)"},
	{Value: "CREATE UNIQUE INDEX ", Label: "CREATE UNIQUE INDEX <name> ON <table> (<columns>)"},
	{Value: "CREATE NULL_FILTERED INDEX ", Label: "CREATE NULL_FILTERED INDEX <name> ON <table> (<columns>)"},
	{Value: "ALTER INDEX ", Label: "ALTER INDEX <name> ADD STORED COLUMN <column>"},
	{Value: "DROP INDEX ", Label: "DROP INDEX <name>"},
	// DDL - Search Index
	{Value: "CREATE SEARCH INDEX ", Label: "CREATE SEARCH INDEX <name> ON <table> (<columns>)"},
	{Value: "ALTER SEARCH INDEX ", Label: "ALTER SEARCH INDEX <name> ADD STORED COLUMN <column>"},
	{Value: "DROP SEARCH INDEX ", Label: "DROP SEARCH INDEX <name>"},
	// DDL - View
	{Value: "CREATE VIEW ", Label: "CREATE VIEW <name> SQL SECURITY INVOKER AS <query>"},
	{Value: "CREATE OR REPLACE VIEW ", Label: "CREATE OR REPLACE VIEW <name> SQL SECURITY INVOKER AS <query>"},
	{Value: "DROP VIEW ", Label: "DROP VIEW <name>"},
	// DDL - Change Stream
	{Value: "CREATE CHANGE STREAM ", Label: "CREATE CHANGE STREAM <name> FOR <target>"},
	{Value: "ALTER CHANGE STREAM ", Label: "ALTER CHANGE STREAM <name> SET ..."},
	{Value: "DROP CHANGE STREAM ", Label: "DROP CHANGE STREAM <name>"},
	// DDL - Sequence
	{Value: "CREATE SEQUENCE ", Label: "CREATE SEQUENCE <name> OPTIONS (sequence_kind='bit_reversed_positive')"},
	{Value: "ALTER SEQUENCE ", Label: "ALTER SEQUENCE <name> SET OPTIONS (...)"},
	{Value: "DROP SEQUENCE ", Label: "DROP SEQUENCE <name>"},
	// DDL - Role / Access Control
	{Value: "CREATE ROLE ", Label: "CREATE ROLE <name>"},
	{Value: "DROP ROLE ", Label: "DROP ROLE <name>"},
	{Value: "GRANT ", Label: "GRANT <privilege> ON TABLE <table> TO ROLE <role>"},
	{Value: "REVOKE ", Label: "REVOKE <privilege> ON TABLE <table> FROM ROLE <role>"},
	// DDL - Model
	{Value: "CREATE MODEL ", Label: "CREATE MODEL <name> INPUT (...) OUTPUT (...) REMOTE OPTIONS (...)"},
	{Value: "CREATE OR REPLACE MODEL ", Label: "CREATE OR REPLACE MODEL <name> INPUT (...) OUTPUT (...) REMOTE OPTIONS (...)"},
	{Value: "ALTER MODEL ", Label: "ALTER MODEL <name> SET OPTIONS (...)"},
	{Value: "DROP MODEL ", Label: "DROP MODEL <name>"},
	// DDL - Statistics
	{Value: "ALTER STATISTICS ", Label: "ALTER STATISTICS <package> SET OPTIONS (...)"},
	{Value: "ANALYZE", Label: "ANALYZE"},
	// DDL - Vector Index
	{Value: "CREATE VECTOR INDEX ", Label: "CREATE VECTOR INDEX <name> ON <table> (<column>) OPTIONS (...)"},
	{Value: "ALTER VECTOR INDEX ", Label: "ALTER VECTOR INDEX <name> ..."},
	{Value: "DROP VECTOR INDEX ", Label: "DROP VECTOR INDEX <name>"},
	// DDL - Property Graph
	{Value: "CREATE PROPERTY GRAPH ", Label: "CREATE PROPERTY GRAPH <name> NODE TABLES (...) EDGE TABLES (...)"},
	{Value: "DROP PROPERTY GRAPH ", Label: "DROP PROPERTY GRAPH <name>"},
	// DDL - Proto Bundle
	{Value: "CREATE PROTO BUNDLE ", Label: "CREATE PROTO BUNDLE (<proto_types>)"},
	{Value: "ALTER PROTO BUNDLE ", Label: "ALTER PROTO BUNDLE INSERT|UPDATE|DELETE (<proto_types>)"},
	{Value: "DROP PROTO BUNDLE", Label: "DROP PROTO BUNDLE"},
	// DDL - Locality Group
	{Value: "CREATE LOCALITY GROUP ", Label: "CREATE LOCALITY GROUP <name> ..."},
	{Value: "ALTER LOCALITY GROUP ", Label: "ALTER LOCALITY GROUP <name> ..."},
	{Value: "DROP LOCALITY GROUP ", Label: "DROP LOCALITY GROUP <name>"},
	// DDL - Placement
	{Value: "CREATE PLACEMENT ", Label: "CREATE PLACEMENT <name> ..."},
	{Value: "DROP PLACEMENT ", Label: "DROP PLACEMENT <name>"},
	// Procedural / Other
	{Value: "CALL ", Label: "CALL <procedure>(<args>)"},
	{Value: "GRAPH ", Label: "GRAPH <property_graph> MATCH ..."},
}

// statementNameItems is computed once on first use from activeStatementDefs and
// sqlSkeletonItems. It is a sync.OnceValue (not an init()) because init() runs
// before Main can merge feature statement defs into activeStatementDefs.
var statementNameItems = sync.OnceValue(func() []fzfItem {
	return append(buildStatementNameItems(), sqlSkeletonItems...)
})

// extractFixedPrefix walks words in a syntax string until it hits a placeholder
// indicator (<, [, {, or ...), returning the keyword prefix.
// For no-arg statements, returns the full syntax (no trailing space).
// For statements with args, returns the keyword prefix with a trailing space.
func extractFixedPrefix(syntax string) string {
	words := strings.Fields(syntax)
	var fixed []string
	for _, w := range words {
		if len(w) > 0 && (w[0] == '<' || w[0] == '[' || w[0] == '{' || strings.HasPrefix(w, "...")) {
			break
		}
		fixed = append(fixed, w)
	}
	if len(fixed) == len(words) {
		// No-arg statement: return full text without trailing space.
		return strings.Join(fixed, " ")
	}
	// Has args: return prefix with trailing space.
	return strings.Join(fixed, " ") + " "
}

// requiresNetwork reports whether the completion type requires a network call.
func requiresNetwork(ct fuzzyCompletionType) bool {
	switch ct {
	case fuzzyCompleteDatabase, fuzzyCompleteTable, fuzzyCompleteRole, fuzzyCompleteOperation,
		fuzzyCompleteView, fuzzyCompleteIndex, fuzzyCompleteChangeStream, fuzzyCompleteSequence, fuzzyCompleteModel,
		fuzzyCompleteSchema, fuzzyCompleteQueryProfile:
		return true
	default:
		return false
	}
}

// unwrapCustomVar extracts the base Variable from a CustomVar, if applicable.
// This is needed because variables wrapped in CustomVar (e.g., for custom setters)
// still have their original type implementing ValidValuesEnumerator on the base.
func unwrapCustomVar(v Variable) Variable {
	if cv, ok := v.(*CustomVar); ok {
		return cv.base
	}
	return v
}

// getCachedCandidates returns cached candidates if the cache is valid, or nil.
func (f *fuzzyFinderCommand) getCachedCandidates(ct fuzzyCompletionType) []fzfItem {
	entry := f.cache[ct]
	if entry.valid(f.cli.SessionHandler.GetSession(), ct != fuzzyCompleteDatabase) {
		return entry.candidates
	}
	return nil
}

// setCachedCandidates stores candidates for database and schema-object completion.
func (f *fuzzyFinderCommand) setCachedCandidates(ct fuzzyCompletionType, candidates []fzfItem) {
	switch ct {
	case fuzzyCompleteDatabase, fuzzyCompleteTable, fuzzyCompleteView, fuzzyCompleteIndex,
		fuzzyCompleteChangeStream, fuzzyCompleteSequence, fuzzyCompleteModel, fuzzyCompleteSchema:
	default:
		return
	}
	session := f.cli.SessionHandler.GetSession()
	if session == nil {
		return
	}
	if f.cache == nil {
		f.cache = make(map[fuzzyCompletionType]*fuzzyCacheEntry)
	}
	f.cache[ct] = &fuzzyCacheEntry{
		candidates:       candidates,
		expiresAt:        time.Now().Add(fuzzyCacheTTL),
		session:          session,
		schemaGeneration: session.SchemaGeneration(),
	}
}

// resolveCandidates returns candidates for the given completion type.
// For statement name completion (ct == 0), returns pre-built items.
// For network-dependent types, checks cache first, then shows a loading indicator and fetches.
func (f *fuzzyFinderCommand) resolveCandidates(ctx context.Context, ct fuzzyCompletionType, completionContext string) ([]fzfItem, error) {
	if ct == 0 {
		return statementNameItems(), nil
	}
	if !requiresNetwork(ct) {
		return f.fetchCandidates(ctx, ct, completionContext)
	}

	// Check cache first.
	if candidates := f.getCachedCandidates(ct); candidates != nil {
		return candidates, nil
	}

	// Cache miss: show loading indicator below the editor.
	rewind := f.editor.GotoEndLine()
	out := f.editor.Out()
	fmt.Fprint(out, "Loading...")
	if err := out.Flush(); err != nil {
		slog.Debug("fuzzy finder: flush loading indicator", "err", err)
	}

	fetchCtx, cancel := context.WithTimeout(ctx, fuzzyFetchTimeout)
	defer cancel()

	candidates, err := f.fetchCandidates(fetchCtx, ct, completionContext)

	// Clear loading indicator and restore cursor.
	fmt.Fprint(out, "\r\033[2K")
	if err := out.Flush(); err != nil {
		slog.Debug("fuzzy finder: flush clear loading", "err", err)
	}
	rewind()

	if err != nil {
		return nil, err
	}

	// Cache the results on success.
	f.setCachedCandidates(ct, candidates)

	return candidates, nil
}

// fetchCandidates returns completion candidates for the given completion type.
func (f *fuzzyFinderCommand) fetchCandidates(ctx context.Context, ct fuzzyCompletionType, completionContext string) ([]fzfItem, error) {
	switch ct {
	case fuzzyCompleteDatabase:
		return f.fetchDatabaseCandidates(ctx)
	case fuzzyCompleteVariable:
		if strings.EqualFold(completionContext, "LOCAL") {
			return f.fetchVariableCandidatesForScope("LOCAL"), nil
		}
		return toFzfItems(f.fetchVariableCandidates()), nil
	case fuzzyCompleteTable:
		return f.fetchTableCandidates(ctx)
	case fuzzyCompleteVariableValue:
		return toFzfItems(f.fetchVariableValueCandidates(completionContext)), nil
	case fuzzyCompleteRole:
		return f.fetchRoleCandidates(ctx, completionContext)
	case fuzzyCompleteOperation:
		return f.fetchOperationCandidates(ctx)
	case fuzzyCompleteView:
		return f.fetchViewCandidates(ctx)
	case fuzzyCompleteIndex:
		return f.fetchIndexCandidates(ctx)
	case fuzzyCompleteChangeStream:
		return f.fetchChangeStreamCandidates(ctx)
	case fuzzyCompleteSequence:
		return f.fetchSequenceCandidates(ctx)
	case fuzzyCompleteModel:
		return f.fetchModelCandidates(ctx)
	case fuzzyCompleteSchema:
		return f.fetchSchemaCandidates(ctx)
	case fuzzyCompleteParam:
		return f.fetchParamCandidates(), nil
	case fuzzyCompleteSetTarget:
		return f.fetchSetTargetCandidates(), nil
	case fuzzyCompletePlanNode:
		return f.fetchPlanNodeCandidates(ctx)
	case fuzzyCompleteQueryProfile:
		return f.fetchQueryProfileCandidates(ctx)
	default:
		return nil, nil
	}
}

// fetchPlanNodeCandidates reads the same current cache as SHOW PLAN NODE, without
// a network lookup or a second cache. Use slice positions because SHOW indexes
// the raw node slice, even when a malformed plan has inconsistent Index fields.
func (f *fuzzyFinderCommand) fetchPlanNodeCandidates(ctx context.Context) ([]fzfItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cache := f.cli.SystemVariables.LastResult.QueryCache
	if cache == nil || cache.QueryPlan == nil {
		return nil, errNoCachedPlan
	}
	var items []fzfItem
	for i, node := range cache.QueryPlan.GetPlanNodes() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if node == nil {
			continue
		}
		// Keep labels single-line and prevent control bytes (including fzf's
		// value/label delimiter) from changing the candidate transport.
		name := []rune(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.IsSpace(r) {
				return ' '
			}
			return r
		}, node.GetDisplayName()))
		if len(name) > 128 {
			name = append(name[:128], '…')
		}
		items = append(items, fzfItem{
			Value: fmt.Sprintf("%d", i),
			Label: fmt.Sprintf("%d %s %s", i, node.GetKind(), strings.Join(strings.Fields(string(name)), " ")),
		})
	}
	return items, nil
}

const queryProfilePreviewRuneLimit = 120

func queryProfilePreviewText(queryText string) string {
	preview := strings.Join(strings.FieldsFunc(queryText, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	runes := []rune(preview)
	if len(runes) > queryProfilePreviewRuneLimit {
		return string(runes[:queryProfilePreviewRuneLimit]) + "…"
	}
	return preview
}

func queryProfileCompletionItems(rows []*queryProfilesRow) []fzfItem {
	sorted := append([]*queryProfilesRow(nil), rows...)
	slices.SortFunc(sorted, func(a, b *queryProfilesRow) int {
		if a == nil && b == nil {
			return 0
		}
		if a == nil {
			return 1
		}
		if b == nil {
			return -1
		}
		if c := b.IntervalEnd.Compare(a.IntervalEnd); c != 0 {
			return c
		}
		if a.TextFingerprint < b.TextFingerprint {
			return -1
		}
		if a.TextFingerprint > b.TextFingerprint {
			return 1
		}
		return 0
	})
	seen := make(map[int64]struct{}, len(sorted))
	items := make([]fzfItem, 0, len(sorted))
	for _, row := range sorted {
		if row == nil {
			continue
		}
		if _, ok := seen[row.TextFingerprint]; ok {
			continue
		}
		seen[row.TextFingerprint] = struct{}{}
		value := fmt.Sprintf("%d", row.TextFingerprint)
		preview := ""
		if row.QueryProfile != nil {
			preview = queryProfilePreviewText(row.QueryProfile.QueryStats.QueryText)
		}
		label := value
		if preview != "" {
			label = value + " " + preview
		}
		items = append(items, fzfItem{Value: value, Label: label})
	}
	return items
}

func (f *fuzzyFinderCommand) fetchQueryProfileCandidates(ctx context.Context) ([]fzfItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.cli == nil || f.cli.SessionHandler == nil {
		return nil, nil
	}
	session := f.cli.SessionHandler.GetSession()
	if session == nil || session.client == nil {
		return nil, nil
	}
	rows, err := fetchQueryProfilesTopHour(ctx, session)
	if err != nil {
		return nil, err
	}
	return queryProfileCompletionItems(rows), nil
}

// fetchDatabaseCandidates lists databases from the current instance.
func (f *fuzzyFinderCommand) fetchDatabaseCandidates(ctx context.Context) ([]fzfItem, error) {
	session := f.cli.SessionHandler.GetSession()
	if session == nil || session.adminClient == nil {
		return nil, nil
	}

	dbIter := session.adminClient.ListDatabases(ctx, &databasepb.ListDatabasesRequest{
		Parent: session.InstancePath(),
	})

	var items []fzfItem
	for db, err := range dbIter.All() {
		if err != nil {
			return nil, err
		}
		matched := extractDatabaseRe.FindStringSubmatch(db.GetName())
		if len(matched) > 1 {
			items = append(items, fzfItem{Value: matched[1]})
		}
	}
	return items, nil
}

// fetchSetTargetCandidates returns the candidates for `SET <target>`: the
// PARAM keyword (query parameter definition) followed by all system variable
// names. PARAM carries a per-item suffix because it is followed by a name,
// not by " = " like variables. Keeping both in one list preserves variable
// completion on bare `SET ` (a single-candidate list would be auto-accepted
// by fzf's --select-1 with no picker shown) while keeping PARAM discoverable.
func (f *fuzzyFinderCommand) fetchSetTargetCandidates() []fzfItem {
	items := []fzfItem{
		{Value: "PARAM", Label: "PARAM (define query parameter)", Suffix: " "},
		{Value: "LOCAL", Label: "LOCAL (transaction-scoped SET)", Suffix: " "},
	}
	return append(items, f.fetchVariableCandidatesForScope("SET")...)
}

// fetchVariableCandidatesForScope uses registry metadata as the source of
// truth for SET eligibility. "LOCAL" requests transaction-local candidates.
func (f *fuzzyFinderCommand) fetchVariableCandidatesForScope(scope string) []fzfItem {
	sv := f.cli.SystemVariables
	if sv == nil || sv.Registry == nil {
		return nil
	}
	info := sv.Registry.ListVariableInfo()
	values := sv.Registry.ListVariables()
	names := make([]string, 0, len(info))
	for name, metadata := range info {
		def := sv.Registry.lookupDef(name)
		if def == nil || metadata.Unimplemented {
			continue
		}
		switch strings.ToUpper(scope) {
		case "LOCAL":
			if !def.localAllowed() || sv.Registry.checkSetPolicy(def) != nil {
				continue
			}
		case "SET":
			if sv.Registry.checkSetPolicy(def) != nil {
				continue
			}
		default:
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	items := make([]fzfItem, 0, len(names))
	for _, name := range names {
		metadata := info[name]
		item := fzfItem{Value: name, Label: name}
		if description := compactCompletionText(metadata.Description, 96); description != "" {
			item.Label += " — " + description
		}
		if value, ok := values[name]; ok && !secretLikeVariableName.MatchString(name) {
			if value = compactCompletionText(value, 48); value != "" {
				item.Label += " [" + value + "]"
			}
		}
		items = append(items, item)
	}
	return items
}

func compactCompletionText(value string, limit int) string {
	value = strings.Join(strings.FieldsFunc(value, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }), " ")
	runes := []rune(value)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return value
}

var secretLikeVariableName = regexp.MustCompile(`(?i)(password|secret|token|credential|private.?key|api.?key)`)

// fetchVariableCandidates returns sorted system variable names from the registry.
func (f *fuzzyFinderCommand) fetchVariableCandidates() []string {
	sv := f.cli.SystemVariables
	if sv == nil {
		return nil
	}
	names := slices.Sorted(maps.Keys(sv.ListVariables()))
	return names
}

// fetchVariableValueCandidates returns valid values for a system variable, if enumerable.
// Values are returned as GoogleSQL literals (e.g., 'TABLE' for strings, TRUE for booleans).
// Returns nil if the variable is unknown or doesn't have constrained values.
func (f *fuzzyFinderCommand) fetchVariableValueCandidates(varName string) []string {
	sv := f.cli.SystemVariables
	if sv == nil || sv.Registry == nil {
		return nil
	}

	v := sv.Registry.GetVariable(varName)
	if v == nil {
		return nil
	}

	// Unwrap CustomVar to check the base handler for ValidValuesEnumerator.
	v = unwrapCustomVar(v)

	if enumerator, ok := v.(ValidValuesEnumerator); ok {
		return enumerator.ValidValues()
	}
	return nil
}

// extractRoleRe extracts the role name from a full database role resource name.
var extractRoleRe = regexp.MustCompile(`databaseRoles/(.+)`)

// fetchRoleCandidates lists database roles for the given database.
func (f *fuzzyFinderCommand) fetchRoleCandidates(ctx context.Context, database string) ([]fzfItem, error) {
	session := f.cli.SessionHandler.GetSession()
	if session == nil || session.adminClient == nil {
		return nil, nil
	}

	dbPath := session.InstancePath() + "/databases/" + database
	roleIter := session.adminClient.ListDatabaseRoles(ctx, &databasepb.ListDatabaseRolesRequest{
		Parent: dbPath,
	})

	var items []fzfItem
	for role, err := range roleIter.All() {
		if err != nil {
			return nil, err
		}
		matched := extractRoleRe.FindStringSubmatch(role.GetName())
		if len(matched) > 1 {
			items = append(items, fzfItem{Value: matched[1]})
		}
	}
	slices.SortFunc(items, func(a, b fzfItem) int {
		return strings.Compare(a.Value, b.Value)
	})
	return items, nil
}

// fetchSchemaObjectCandidates queries INFORMATION_SCHEMA with 2 columns (schema, name)
// and returns schema-qualified fzfItems. Used by fetchTableCandidates and similar functions.
func (f *fuzzyFinderCommand) fetchSchemaObjectCandidates(ctx context.Context, query, funcName string) ([]fzfItem, error) {
	session := f.cli.SessionHandler.GetSession()
	if session == nil || session.client == nil {
		return nil, nil
	}

	iter := session.client.Single().QueryWithOptions(ctx, spanner.Statement{SQL: query}, directedReadQueryOptions(session.systemVariables.Query.DirectedRead))
	defer iter.Stop()

	var items []fzfItem
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", funcName, err)
		}

		var schema, name string
		if err := row.Columns(&schema, &name); err != nil {
			return nil, fmt.Errorf("%s: %w", funcName, err)
		}

		if schema == "" {
			items = append(items, fzfItem{Value: name})
		} else {
			items = append(items, fzfItem{Value: schema + "." + name})
		}
	}
	return items, nil
}

// fetchTableCandidates lists table names from INFORMATION_SCHEMA.TABLES.
// Returns table names formatted as "schema.name" for non-default schemas, or just "name" for default schema.
func (f *fuzzyFinderCommand) fetchTableCandidates(ctx context.Context) ([]fzfItem, error) {
	return f.fetchSchemaObjectCandidates(ctx,
		`SELECT TABLE_SCHEMA, TABLE_NAME FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_CATALOG = '' ORDER BY TABLE_SCHEMA, TABLE_NAME`,
		"fetchTableCandidates")
}

// fetchViewCandidates lists views from INFORMATION_SCHEMA.VIEWS.
func (f *fuzzyFinderCommand) fetchViewCandidates(ctx context.Context) ([]fzfItem, error) {
	return f.fetchSchemaObjectCandidates(ctx,
		`SELECT TABLE_SCHEMA, TABLE_NAME FROM INFORMATION_SCHEMA.VIEWS WHERE TABLE_CATALOG = '' ORDER BY TABLE_SCHEMA, TABLE_NAME`,
		"fetchViewCandidates")
}

// fetchIndexCandidates lists indexes from INFORMATION_SCHEMA.INDEXES.
// Excludes primary keys and managed (FK backing) indexes.
func (f *fuzzyFinderCommand) fetchIndexCandidates(ctx context.Context) ([]fzfItem, error) {
	return f.fetchSchemaObjectCandidates(ctx,
		`SELECT TABLE_SCHEMA, INDEX_NAME FROM INFORMATION_SCHEMA.INDEXES WHERE TABLE_CATALOG = '' AND INDEX_TYPE != 'PRIMARY_KEY' AND SPANNER_IS_MANAGED = FALSE ORDER BY TABLE_SCHEMA, INDEX_NAME`,
		"fetchIndexCandidates")
}

// fetchChangeStreamCandidates lists change streams from INFORMATION_SCHEMA.CHANGE_STREAMS.
func (f *fuzzyFinderCommand) fetchChangeStreamCandidates(ctx context.Context) ([]fzfItem, error) {
	return f.fetchSchemaObjectCandidates(ctx,
		`SELECT CHANGE_STREAM_SCHEMA, CHANGE_STREAM_NAME FROM INFORMATION_SCHEMA.CHANGE_STREAMS WHERE CHANGE_STREAM_CATALOG = '' ORDER BY CHANGE_STREAM_SCHEMA, CHANGE_STREAM_NAME`,
		"fetchChangeStreamCandidates")
}

// fetchSequenceCandidates lists sequences from INFORMATION_SCHEMA.SEQUENCES.
func (f *fuzzyFinderCommand) fetchSequenceCandidates(ctx context.Context) ([]fzfItem, error) {
	return f.fetchSchemaObjectCandidates(ctx,
		`SELECT SCHEMA, NAME FROM INFORMATION_SCHEMA.SEQUENCES WHERE CATALOG = '' ORDER BY SCHEMA, NAME`,
		"fetchSequenceCandidates")
}

// fetchModelCandidates lists models from INFORMATION_SCHEMA.MODELS.
func (f *fuzzyFinderCommand) fetchModelCandidates(ctx context.Context) ([]fzfItem, error) {
	return f.fetchSchemaObjectCandidates(ctx,
		`SELECT MODEL_SCHEMA, MODEL_NAME FROM INFORMATION_SCHEMA.MODELS WHERE MODEL_CATALOG = '' ORDER BY MODEL_SCHEMA, MODEL_NAME`,
		"fetchModelCandidates")
}

// fetchSchemaCandidates lists schema names from INFORMATION_SCHEMA.SCHEMATA.
func (f *fuzzyFinderCommand) fetchSchemaCandidates(ctx context.Context) ([]fzfItem, error) {
	session := f.cli.SessionHandler.GetSession()
	if session == nil || session.client == nil {
		return nil, nil
	}

	iter := session.client.Single().QueryWithOptions(ctx, spanner.Statement{
		SQL: `SELECT SCHEMA_NAME FROM INFORMATION_SCHEMA.SCHEMATA WHERE CATALOG_NAME = '' ORDER BY SCHEMA_NAME`,
	}, directedReadQueryOptions(session.systemVariables.Query.DirectedRead))
	defer iter.Stop()

	var items []fzfItem
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("fetchSchemaCandidates: %w", err)
		}

		var name string
		if err := row.Columns(&name); err != nil {
			return nil, fmt.Errorf("fetchSchemaCandidates: %w", err)
		}

		items = append(items, fzfItem{Value: name})
	}
	return items, nil
}

// fetchOperationCandidates lists DDL operations from the current database.
// Value is the short operation ID and is what completion inserts.
// Label starts with that same ID, then the DDL text, so either can be matched.
func (f *fuzzyFinderCommand) fetchOperationCandidates(ctx context.Context) ([]fzfItem, error) {
	session := f.cli.SessionHandler.GetSession()
	if session == nil || session.adminClient == nil {
		return nil, nil
	}

	var items []fzfItem
	for op, err := range session.adminClient.ListOperations(ctx, &longrunningpb.ListOperationsRequest{
		Name: session.DatabasePath() + "/operations",
	}).All() {
		if err != nil {
			return nil, err
		}

		if op.GetMetadata().GetTypeUrl() != "type.googleapis.com/google.spanner.admin.database.v1.UpdateDatabaseDdlMetadata" {
			continue
		}

		var md databasepb.UpdateDatabaseDdlMetadata
		if err := op.GetMetadata().UnmarshalTo(&md); err != nil {
			continue
		}

		// Short ID is the last path segment. Prefix it onto the label; keep
		// the inserted Value as the ID and the DDL body multiline.
		parts := strings.Split(op.GetName(), "/")
		opID := parts[len(parts)-1]
		label := opID + "\n" + strings.Join(md.GetStatements(), ";\n") + ";"
		items = append(items, fzfItem{Value: opID, Label: label})
	}
	return items, nil
}

// fetchParamCandidates returns query parameter names from the current session.
// Each candidate's Value is the parameter name and Label shows
// "name [KIND] TYPE". Like SHOW PARAMS, it leaves out the value, which may be a
// secret or a large retained result.
func (f *fuzzyFinderCommand) fetchParamCandidates() []fzfItem {
	sv := f.cli.SystemVariables
	if sv == nil {
		return nil
	}

	params := sv.Params
	if len(params) == 0 {
		return nil
	}

	names := slices.Sorted(maps.Keys(params))
	items := make([]fzfItem, 0, len(names))
	for _, name := range names {
		v := params[name]
		typ, _, _ := parameterDescription(v)
		items = append(items, fzfItem{
			Value: name,
			Label: fmt.Sprintf("%s [%s] %s", name, paramKind(v), typ),
		})
	}
	return items
}

func completionNotice(err error) string {
	if errors.Is(err, context.Canceled) {
		return ""
	}
	if errors.Is(err, errNoCachedPlan) {
		return "No cached query plan. Try EXPLAIN or set CLI_QUERY_MODE = 'PLAN'."
	}
	if err != nil {
		return "Could not load completion candidates. Retry, or set CLI_LOG_LEVEL = 'DEBUG' for details."
	}
	return "No completion candidates."
}

// showCompletionNotice writes below the active editor line and then redraws
// the visible editor rows, keeping feedback out of the editable input buffer.
func (f *fuzzyFinderCommand) showCompletionNotice(B *readline.Buffer, message string) {
	if message == "" || f.editor == nil {
		return
	}
	out := f.editor.Out()
	if B != nil {
		f.editor.Sync(B.String())
	}
	f.editor.GotoEndLine()
	fmt.Fprintln(out, message)
	if err := out.Flush(); err != nil {
		slog.Debug("fuzzy finder: flush completion notice", "err", err)
	}
	rows := f.editor.PrintFromLine(f.editor.Headline())
	rows -= f.editor.CursorLine() - f.editor.Headline()
	if rows > 0 {
		fmt.Fprintf(out, "\x1b[%dF", rows)
	}
	if B != nil && B.Out != nil {
		B.RepaintLastLine()
	}
	if err := out.Flush(); err != nil {
		slog.Debug("fuzzy finder: restore completion input", "err", err)
	}
}
