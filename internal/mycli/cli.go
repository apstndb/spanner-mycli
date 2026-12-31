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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hymkor/go-multiline-ny"
	"golang.org/x/term"

	"github.com/apstndb/go-tabwrap"
	"github.com/samber/lo"
	"google.golang.org/protobuf/types/known/timestamppb"

	"cloud.google.com/go/spanner"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
)

const (
	exitCodeSuccess = 0
	exitCodeError   = 1
)

type Cli struct {
	SessionHandler  *SessionHandler
	SystemVariables *systemVariables
	waitingStatus   string
}

func NewCli(ctx context.Context, credential []byte, sysVars *systemVariables) (*Cli, error) {
	// Store the raw credential once on the durable startup config so features
	// (BigQuery) can build their own clients via Session.CredentialBytes()
	// regardless of USE/DETACH session replacement (#778 §4.6). The defensive
	// copy avoids retaining the caller-owned slice.
	if len(credential) > 0 {
		sysVars.Config.Credential = append([]byte(nil), credential...)
	}

	session, err := createSession(ctx, credential, sysVars)
	if err != nil {
		return nil, err
	}

	sessionHandler := NewSessionHandler(session)

	// StreamManager now manages the TTY stream internally

	return &Cli{
		SessionHandler:  sessionHandler,
		SystemVariables: sysVars,
	}, nil
}

// GetWriter returns the current output writer (with or without tee)
func (c *Cli) GetWriter() io.Writer {
	return c.SystemVariables.StreamManager.GetWriter()
}

// GetTtyStream returns the TTY stream for terminal operations
func (c *Cli) GetTtyStream() *os.File {
	return c.SystemVariables.StreamManager.GetTtyStream()
}

// GetErrStream returns the error stream
func (c *Cli) GetErrStream() io.Writer {
	return c.SystemVariables.StreamManager.GetErrStream()
}

// GetInStream returns the input stream
func (c *Cli) GetInStream() io.ReadCloser {
	return c.SystemVariables.StreamManager.GetInStream()
}

func (c *Cli) RunInteractive(ctx context.Context) error {
	// Only check database existence if we're not in detached mode
	if !c.SessionHandler.IsDetached() {
		exists, err := c.SessionHandler.DatabaseExists(ctx)
		if err != nil {
			return NewExitCodeError(c.ExitOnError(err))
		}

		if !exists {
			return NewExitCodeError(c.ExitOnError(fmt.Errorf("unknown database %q", c.SystemVariables.Connection.Database)))
		}
	}
	fmt.Fprintf(c.GetWriter(), "Connected: %s\n", c.connectionSummary())

	ed, history, err := initializeMultilineEditor(c)
	if err != nil {
		return NewExitCodeError(c.ExitOnError(err))
	}
	c.SystemVariables.interactiveHistory = history
	if c.SystemVariables.Feature.FuzzyFinderKey == "C_T" {
		fmt.Fprintln(c.GetWriter(), `Tip: HELP OUTPUT; or \? for keys and meta-commands. Ctrl+T completes; Ctrl+C cancels input.`)
	} else {
		fmt.Fprintln(c.GetWriter(), `Tip: HELP OUTPUT; or \? for keys and meta-commands. Ctrl+C cancels input.`)
	}

	// ensure reset
	c.waitingStatus = ""

	for {
		// Reset everytime to reflect system variable
		setLineEditor(ed, c.SystemVariables.Display.EnableHighlight)

		input, err := c.readInputLine(ctx, ed)
		if err != nil {
			switch {
			case errors.Is(err, io.EOF):
				fmt.Fprintln(c.GetWriter(), "Bye")
				return NewExitCodeError(c.handleExit())
			case isInterrupted(err):
				// Ctrl+C while editing is an intentional discard, not a query
				// execution failure. Execution errors still use the normal path.
				continue
			default:
				c.PrintInteractiveError(err)
				continue
			}
		}

		stmt, err := c.parseStatement(input)
		if err != nil {
			// Keep the original editor text, including comments and delimiters,
			// available for correction without adding rejected SQL to history.
			ed.SetDefault(ed.Lines())
			c.PrintInteractiveError(err)
			continue
		}

		recordInteractiveHistory(history, stmt, input.statement)

		if exitCode, processed := c.handleSpecialStatements(ctx, stmt); processed {
			if exitCode >= 0 {
				return NewExitCodeError(exitCode)
			}
			continue
		}

		preInput, err := c.executeStatementInteractive(ctx, stmt, input)
		if err != nil {
			c.PrintInteractiveError(err)
			continue
		}

		ed.SetDefault(strings.Split(preInput, "\n"))
	}
}

func recordInteractiveHistory(history History, stmt Statement, input string) {
	// Secure Context belongs to this connection. Do not persist its input
	// in the history file or offer it for recall on another connection.
	if _, ok := stmt.(*SetSecureContextStatement); ok {
		return
	}
	if !IsMetaCommand(input) {
		input += ";"
	}
	history.Add(input)
}

// connectionSummary uses the adopted session identity, so failed USE attempts
// cannot advertise a database or role that was never connected successfully.
func (c *Cli) connectionSummary() string {
	session := c.SessionHandler.GetSession()
	identity := session.connection
	database := identity.Database
	if session.IsDetached() {
		database = "*detached*"
	}
	role := identity.Role
	if role == "" {
		role = "(default)"
	}
	config := session.systemVariables.Config
	endpoint := "(client default)"
	// The Spanner client applies the emulator endpoint after caller options,
	// so it also takes precedence over an explicitly configured host here.
	if host := os.Getenv("SPANNER_EMULATOR_HOST"); host != "" {
		endpoint = host
	} else if config.Host != "" {
		endpoint = net.JoinHostPort(config.Host, strconv.Itoa(config.Port))
	}
	return fmt.Sprintf("project=%q, instance=%q, database=%q, role=%q, endpoint=%q",
		identity.Project, identity.Instance, database, role, endpoint)
}

// readInputLine reads and processes an input line from the editor.
func (c *Cli) readInputLine(ctx context.Context, ed *multiline.Editor) (*inputStatement, error) {
	input, err := readInteractiveInput(ctx, ed)
	if err != nil {
		return nil, err
	}

	return input, nil
}

// parseStatement parses the input statement.
func (c *Cli) parseStatement(input *inputStatement) (Statement, error) {
	// Check if this is a meta command
	if IsMetaCommand(input.statement) {
		return ParseMetaCommand(input.statement)
	}
	return BuildStatementWithCommentsWithMode(input.statementWithoutComments, input.statement, c.SystemVariables.Query.BuildStatementMode)
}

// handleSpecialStatements handles special client-side statements.
// Returns (exitCode, processed) where:
// - exitCode: if >= 0, the function should return this exit code
// - processed: if true, the main loop should continue (either returning exitCode or skipping to next iteration)
func (c *Cli) handleSpecialStatements(ctx context.Context, stmt Statement) (exitCode int, processed bool) {
	// Handle ExitStatement
	if _, ok := stmt.(*ExitStatement); ok {
		fmt.Fprintln(c.GetWriter(), "Bye")
		return c.handleExit(), true
	}

	// Handle SourceMetaCommand
	if s, ok := stmt.(*SourceMetaCommand); ok {
		err := c.executeSourceFile(ctx, s.FilePath)
		if err != nil {
			c.PrintInteractiveError(err)
		}
		return -1, true
	}

	// Handle DropDatabaseStatement
	if s, ok := stmt.(*DropDatabaseStatement); ok {
		if c.SystemVariables.Connection.Database == s.DatabaseId {
			c.PrintInteractiveError(
				fmt.Errorf("database %q is currently used, it can not be dropped", s.DatabaseId),
			)
			return -1, true
		}

		// Interactive confirmations require a TTY
		ttyStream := c.GetTtyStream()
		if ttyStream == nil {
			c.PrintInteractiveError(fmt.Errorf("cannot confirm DROP DATABASE without a TTY for output; stdout is not a terminal"))
			return -1, true
		}
		if !confirm(c.GetInStream(), ttyStream, fmt.Sprintf("Database %q will be dropped.\nDo you want to continue?", s.DatabaseId)) {
			return -1, true
		}
	}

	return -1, false
}

// executeStatementInteractive executes the statement and displays the result.
func (c *Cli) executeStatementInteractive(ctx context.Context, stmt Statement, input *inputStatement) (string, error) {
	preInput, err := c.executeStatement(ctx, stmt, true, interactiveEchoText(input.statement), c.GetWriter())
	if err != nil {
		return "", err
	}

	return preInput, nil
}

func (c *Cli) updateSystemVariables(result *Result) {
	// Update timestamps - both ReadTimestamp and CommitTimestamp are now separate fields
	c.SystemVariables.LastResult.ReadTimestamp = result.ReadTimestamp
	c.SystemVariables.LastResult.CommitTimestamp = result.CommitTimestamp

	if result.CommitStats != nil {
		var ts *timestamppb.Timestamp
		if !result.CommitTimestamp.IsZero() {
			ts = timestamppb.New(result.CommitTimestamp)
		}
		c.SystemVariables.LastResult.CommitResponse = &sppb.CommitResponse{CommitStats: result.CommitStats, CommitTimestamp: ts}
	} else {
		c.SystemVariables.LastResult.CommitResponse = nil
	}
}

// executeSourceFile executes SQL statements from a local file, process
// substitution, or an explicit file/http/https/gs URI. The complete script is
// loaded and parsed before any statement runs. Remote scripts execute against
// the selected connection; GCS uses the process ADC. Nested SOURCE is rejected
// by buildCommands (batch-mode meta-command ban).
func (c *Cli) executeSourceFile(ctx context.Context, filePath string) error {
	contents, err := loadSQLInput(ctx, filePath, defaultSQLInputFileOptions())
	if err != nil {
		return err
	}

	// Parse the entire file before executing any statement (same as batch mode).
	// IMPORTANT: buildCommands explicitly rejects meta-commands (including \.) with the error
	// "meta commands are not supported in batch mode". This means nested sourcing
	// (i.e., having \. commands within a sourced file) is not possible by design.
	// Meta-commands are only processed in the interactive mode's main loop.
	cmds, err := buildCommands(string(contents), c.SystemVariables.Query.BuildStatementMode)
	if err != nil {
		return fmt.Errorf("failed to parse SQL from file %s: %w", filePath, err)
	}

	// Execute each statement sequentially
	for i, cmd := range cmds {
		// SOURCE continues past EXIT without closing the session. Batch mode
		// treats EXIT as the end of execution (see RunBatch).
		if _, ok := cmd.stmt.(*ExitStatement); ok {
			continue
		}

		// Execute the statement in interactive mode to get proper output formatting
		_, err = c.executeStatement(ctx, cmd.stmt, true, cmd.echoText(), c.GetWriter())
		if err != nil {
			return fmt.Errorf("error executing statement %d from file %s: %w", i+1, filePath, err)
		}
	}

	return nil
}

// executeStartupSQL runs --init-command / --init-command-add after connect.
// Each flag value is parsed on its own so adjacent flags cannot glue across a
// trailing line comment. Failures abort startup. EXIT is rejected so an init
// script cannot close the session before the main input or interactive loop.
// In MCP mode the output goes to the error stream, because stdout carries only
// protocol messages.
func (c *Cli) executeStartupSQL(ctx context.Context, parts []string) error {
	out := c.GetWriter()
	if c.SystemVariables.Config.MCP {
		out = c.GetErrStream()
	}

	var cmds []command
	for _, sql := range parts {
		parsed, err := buildCommands(sql, c.SystemVariables.Query.BuildStatementMode)
		if err != nil {
			c.PrintBatchError(err)
			return NewExitCodeError(exitCodeError)
		}
		cmds = append(cmds, parsed...)
	}

	for _, cmd := range cmds {
		if _, ok := cmd.stmt.(*ExitStatement); ok {
			c.PrintBatchError(errors.New("EXIT is not allowed in --init-command"))
			return NewExitCodeError(exitCodeError)
		}
		if _, err := c.executeStatement(ctx, cmd.stmt, false, "", out); err != nil {
			c.PrintBatchError(err)
			return NewExitCodeError(exitCodeError)
		}
	}
	return nil
}

func (c *Cli) RunBatch(ctx context.Context, input string) error {
	cmds, err := buildCommands(input, c.SystemVariables.Query.BuildStatementMode)
	if err != nil {
		c.PrintBatchError(err)
		return NewExitCodeError(exitCodeError)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go handleInterrupt(ctx, cancel)

	for _, cmd := range cmds {
		if _, ok := cmd.stmt.(*ExitStatement); ok {
			return NewExitCodeError(c.handleExit())
		}

		_, err = c.executeStatement(ctx, cmd.stmt, false, cmd.echoText(), c.GetWriter())
		if err != nil {
			c.PrintBatchError(err)
			return NewExitCodeError(exitCodeError)
		}
	}

	return nil
}

// handleExit processes EXIT statement.
func (c *Cli) handleExit() int {
	c.SessionHandler.Close()
	return exitCodeSuccess
}

func (c *Cli) ExitOnError(err error) int {
	c.SessionHandler.Close()
	printError(c.GetErrStream(), err)
	return exitCodeError
}

func (c *Cli) PrintInteractiveError(err error) {
	printError(c.GetErrStream(), err)
}

func printError(w io.Writer, err error) {
	code := spanner.ErrCode(err)
	before, _, found := strings.Cut(err.Error(), "spanner:")
	if code == codes.Unknown || !found {
		fmt.Fprintf(w, "ERROR: %s\n", err)
		return
	}

	desc := spanner.ErrDesc(err)

	unescaped := strings.NewReplacer(`\"`, `"`,
		`\'`, `'`,
		`\\`, `\`,
		`\n`, "\n").Replace(desc)

	fmt.Fprintf(w, "ERROR: %vspanner: code=%q, desc: %v\n", before, code, unescaped)
}

func (c *Cli) PrintBatchError(err error) {
	printError(c.GetErrStream(), err)
}

// PrintResult prints a buffered result with the output decorations and the
// CLI_USE_PAGER pager applied. Statement execution does not go through this
// method (executeStatement shares one resultSink between streamed rows and
// the buffered display); it remains for direct callers holding a Result.
func (c *Cli) PrintResult(screenWidth int, result *Result, interactive bool, input string, w io.Writer) error {
	// If no writer is provided, use the CLI's OutStream
	if w == nil {
		w = c.GetWriter()
	}

	// PrintResult has no statement context; pager lifetime is stdin EOF plus
	// Wait. executeStatement passes its cancellable context instead.
	sink := c.newResultSink(context.Background(), w, input)
	if err := printResult(c.SystemVariables, screenWidth, sink, result, interactive); err != nil {
		sink.abort()
		return err
	}
	return sink.finish()
}

func (c *Cli) PrintProgressingMark(w io.Writer) func() {
	// Progress marks use terminal control characters, so they should always
	// go to TtyOutStream to avoid polluting tee output. If no TTY is available,
	// disable progress marks. w is the statement destination and is intentionally
	// unused: progress must never enter tee files or MCP capture.
	ttyStream := c.GetTtyStream()
	if ttyStream == nil {
		return func() {}
	}
	return startProgressingMark(ttyStream)
}

// startProgressingMark writes a spinner to w until the returned stop func is
// called. stop is idempotent: it signals cancellation, waits for the goroutine
// to exit (so an in-flight write completes), then clears the mark once.
func startProgressingMark(w io.Writer) func() {
	if w == nil {
		return func() {}
	}

	progressMarks := []string{`-`, `\`, `|`, `/`}
	ticker := time.NewTicker(progressingMarkInterval)
	done := make(chan struct{})
	exited := make(chan struct{})

	go func() {
		defer close(exited)
		defer ticker.Stop()

		// wait to avoid corruption with first output of command
		select {
		case <-ticker.C:
		case <-done:
			return
		}

		i := 0
		for {
			select {
			case <-ticker.C:
				mark := progressMarks[i%len(progressMarks)]
				fmt.Fprintf(w, "\r%s", mark)
				i++
			case <-done:
				return
			}
		}
	}()

	return sync.OnceFunc(func() {
		close(done)
		<-exited
		fmt.Fprintf(w, "\r \r") // ensure to clear progressing mark
	})
}

// progressingMarkInterval is the spinner tick. Tests may shorten it; they
// must not run in parallel with other progress-mark tests while it is changed.
var progressingMarkInterval = 100 * time.Millisecond

var (
	promptRe               = regexp.MustCompile(`(%[^{])|%\{[^}]+}`)
	promptSystemVariableRe = regexp.MustCompile(`%\{([^}]+)}`)
)

// getInterpolatedPrompt returns the prompt string with the values of system variables interpolated.
func (c *Cli) getInterpolatedPrompt(prompt string) string {
	sysVars := c.SessionHandler.GetSession().systemVariables
	return promptRe.ReplaceAllStringFunc(prompt, func(s string) string {
		switch s {
		case "%%":
			return "%"
		case "%n":
			return "\n"
		case "%p":
			return sysVars.Connection.Project
		case "%i":
			return sysVars.Connection.Instance
		case "%d":
			if c.SessionHandler.IsDetached() {
				return "*detached*"
			}
			return sysVars.Connection.Database
		case "%t":
			switch {
			case c.SessionHandler.txn.InReadWriteTransaction():
				return "(rw txn)"
			case c.SessionHandler.txn.InReadOnlyTransaction():
				return "(ro txn)"
			case c.SessionHandler.txn.InPendingTransaction():
				return "(txn)"
			default:
				return ""
			}
		case "%R":
			return tabwrap.FillLeft(
				lo.CoalesceOrEmpty(strings.ReplaceAll(c.waitingStatus, "*/", "/*"), "-"), 3)
		default:
			// Check if it's a system variable pattern %{...}
			matches := promptSystemVariableRe.FindStringSubmatch(s)
			if len(matches) > 1 {
				varName := matches[1]
				value, err := sysVars.Get(varName)
				if err != nil {
					// Return error pattern to be interpolated.
					return fmt.Sprintf("INVALID_VAR{%v}", varName)
				}
				return value[varName]
			}
			// For unrecognized percent sequences, return them unchanged
			return s
		}
	})
}

func confirm(in io.Reader, out io.Writer, msg string) bool {
	fmt.Fprintf(out, "%s [yes/no] ", msg)

	s := bufio.NewScanner(in)
	for {
		if !s.Scan() {
			return false
		}
		switch strings.ToLower(s.Text()) {
		case "yes":
			return true
		case "no":
			return false
		default:
			fmt.Fprint(out, "Please answer yes or no: ")
		}
	}
}

func (c *Cli) executeStatement(ctx context.Context, stmt Statement, interactive bool, input string, w io.Writer) (string, error) {
	// If no writer is provided, use the CLI's OutStream
	if w == nil {
		w = c.GetWriter()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // Ensure context is cancelled when function returns

	// Start interrupt handler in interactive mode only
	if interactive {
		go handleInterrupt(ctx, cancel)
	}

	// Setup progress mark and timing
	t0 := time.Now()
	// Only call setupProgressMark in interactive mode. The same stop is
	// handed to the resultSink so first emission joins the spinner, and
	// deferred so cancellation and error-before-output still reap it.
	var stop func()
	if interactive {
		stop = c.setupProgressMark(stmt, w)
	} else {
		stop = func() {}
	}
	defer stop()

	// Execute the statement, routing streamed output to the caller-provided
	// writer. This keeps streaming formats and DUMP on the same destination
	// as buffered display (notably the MCP handler's capture buffer).
	//
	// Non-meta statements stream through a resultSink so the output
	// decorations (markdown fence, input echo) and the CLI_USE_PAGER pager
	// apply to streamed rows in the correct order; buffered display below
	// shares the same sink. Meta commands keep the undecorated, unpaged
	// direct writer (they also skip displayResult).
	_, isMetaCommand := stmt.(MetaCommandStatement)
	outW := w
	var sink *resultSink
	// Hold the CLI execution/result frame before sink.abort is registered so
	// LIFO runs pager/error cleanup inside the hold, then releases. The hold
	// is manager-level so a newly installed owner (BEGIN RW) is covered
	// through output.
	if c.SessionHandler != nil && c.SessionHandler.txn != nil {
		c.SessionHandler.txn.beginIdleResultHold()
		defer c.SessionHandler.txn.endIdleResultHold()
	}
	if !isMetaCommand {
		sink = c.newResultSink(ctx, w, input)
		sink.beforeStart = stop
		// On the error path abort() closes a fence opened by already-streamed
		// rows and releases the pager; if nothing was written it stays silent.
		defer sink.abort()
		outW = sink
	}
	out := OperationOutput{
		w: outW,
		// Resolve the width against the caller's writer, not the sink: the
		// pager pipe is never a terminal.
		screenWidth: func() int { return c.resolveScreenWidth(w) },
	}
	result, err := c.SessionHandler.ExecuteStatementWithOutput(ctx, stmt, out)

	// Stop progress after execution so messages written to w (not the sink)
	// and buffered display do not interleave with the spinner. Streaming
	// already stopped at the first sink byte via beforeStart; this call is
	// idempotent. defer stop() still covers panic and error-before-output.
	stop()
	elapsed := time.Since(t0).Seconds()

	if err != nil {
		if spanner.ErrCode(err) == codes.Aborted {
			// Once the transaction is aborted, the underlying session gains higher lock priority for the next transaction.
			// This makes the result of subsequent transaction in spanner-cli inconsistent, so we recreate the client to replace
			// the Cloud Spanner's session with new one to revert the lock priority of the session.
			// Recoverable SAVEPOINT abort keeps the logical owner attached; RecreateClient
			// would construct a replacement and then SetClient would reject it. Skip that
			// extra connection attempt and preserve the original Aborted error. Terminal
			// abort paths retire the owner first.
			if !c.SessionHandler.txn.hasLiveLogicalOwner() {
				innerErr := c.SessionHandler.RecreateClient(ctx)
				if innerErr != nil {
					err = errors.Join(err, innerErr)
				}
			}
		}
		return "", err
	} else {
		// Handle special output messages for session-changing statements
		switch stmt.(type) {
		case *UseStatement, *UseDatabaseMetaCommand:
			if interactive {
				fmt.Fprintf(w, "Database changed: %s\n", c.connectionSummary())
			} else {
				fmt.Fprintln(w, "Database changed")
			}
		case *DetachStatement:
			fmt.Fprintln(w, "Detached from database")
		}
	}

	// Update result stats and system variables
	c.updateResultStats(result, elapsed)

	// Display the result (skip for meta commands)
	if !isMetaCommand {
		if err := c.displayResult(sink, result, interactive, w); err != nil {
			if c.SessionHandler != nil && c.SessionHandler.txn != nil {
				err = c.SessionHandler.txn.handleBufferedOutputFailure(ctx, result.capture, err)
				c.SessionHandler.txn.restoreLocalVarsIfIdle()
			}
			return "", fmt.Errorf("failed to display result: %w", err)
		}
	}

	return result.PreInput, nil
}

// setupProgressMark sets up the progress mark display for the statement execution.
// Returns a function to stop the progress mark.
// Statements that have their own progress displays (like DDL operations or SHOW OPERATION SYNC)
// or that use streaming output (like DUMP statements) are excluded to avoid conflicting progress indicators.
// Streaming SELECT is not predicted here: progress may spin until the result
// sink emits its first byte, which joins this stop before any result output.
func (c *Cli) setupProgressMark(stmt Statement, w io.Writer) func() {
	switch stmt.(type) {
	case *DdlStatement, *SyncProtoStatement, *BulkDdlStatement, *RunBatchStatement, *ExitStatement, *ShowOperationStatement,
		// TODO: This is a temporary fix. DUMP statements will eventually output directly to files in interactive mode,
		// making progress mark suppression unnecessary. Progress marks don't appear in batch mode anyway.
		*DumpDatabaseStatement, *DumpSchemaStatement, *DumpTablesStatement:
		return func() {}
	default:
		return c.PrintProgressingMark(w)
	}
}

// updateResultStats updates the result stats and system variables.
func (c *Cli) updateResultStats(result *Result, elapsed float64) {
	// only SELECT statement has the elapsed time measured by the server
	if result.Stats.ElapsedTime == "" {
		result.Stats.ElapsedTime = fmt.Sprintf("%0.2f sec", elapsed)
	}

	if !result.KeepVariables {
		c.updateSystemVariables(result)
	}
}

// GetTerminalSize returns the width of the terminal for the given io.Writer.
// It attempts to type assert the writer to *os.File to get the file descriptor.
// Returns an error if the terminal size cannot be determined.
func GetTerminalSize(w io.Writer) (int, error) {
	// Try to type assert to *os.File
	f, ok := w.(*os.File)
	if !ok {
		return 0, fmt.Errorf("writer is not a file")
	}

	// Get terminal size using the file descriptor
	width, _, err := term.GetSize(int(f.Fd()))
	if err != nil {
		return 0, err
	}

	return width, nil
}

// GetTerminalSizeWithTty returns the width of the terminal.
// It uses the TtyOutStream from StreamManager if available, otherwise falls back to
// attempting to type assert the writer to *os.File.
// Returns an error if the terminal size cannot be determined.
func (c *Cli) GetTerminalSizeWithTty(w io.Writer) (int, error) {
	var f *os.File

	// Prefer TtyOutStream if available
	ttyStream := c.GetTtyStream()
	if ttyStream != nil {
		f = ttyStream
	} else {
		// Fallback to type assertion
		var ok bool
		f, ok = w.(*os.File)
		if !ok {
			return 0, fmt.Errorf("writer is not a file and TtyOutStream is not set")
		}
	}

	// Get terminal size using the file descriptor
	width, _, err := term.GetSize(int(f.Fd()))
	if err != nil {
		return 0, err
	}

	return width, nil
}

// resolveScreenWidth returns the display width used for wrapping: the fixed
// width when configured, the terminal width when CLI_AUTOWRAP is on and a
// terminal is available, and effectively unlimited otherwise. It is the
// single width source for both buffered display and streamed rendering.
func (c *Cli) resolveScreenWidth(w io.Writer) int {
	if !c.SystemVariables.Display.AutoWrap {
		return math.MaxInt
	}
	if c.SystemVariables.Display.FixedWidth != nil {
		return int(*c.SystemVariables.Display.FixedWidth)
	}
	width, err := c.GetTerminalSizeWithTty(w)
	if err != nil {
		// Warn because CLI_AUTOWRAP = TRUE cannot be honored without a width.
		slog.Warn("failed to get terminal size", "err", err)
		return math.MaxInt
	}
	return width
}

// displayResult displays the result of the statement execution through the
// per-statement sink (which may already carry streamed rows) and finalizes
// the sink: closing decoration, pager shutdown. w is the undecorated
// destination used for width resolution and the interactive trailing newline
// (written after the pager exits, as before).
// It returns an error if the output operation fails.
func (c *Cli) displayResult(sink *resultSink, result *Result, interactive bool, w io.Writer) error {
	// If no writer is provided, use the CLI's OutStream
	if w == nil {
		w = c.GetWriter()
	}

	if err := printResult(c.SystemVariables, c.resolveScreenWidth(w), sink, result, interactive); err != nil {
		return err
	}
	if err := sink.finish(); err != nil {
		return err
	}

	if interactive {
		if _, err := fmt.Fprintf(w, "\n"); err != nil {
			return err
		}
	}

	return nil
}

func handleInterrupt(ctx context.Context, cancel context.CancelFunc) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)
	defer signal.Stop(c)

	select {
	case <-c:
		cancel()
	case <-ctx.Done():
		// Context cancelled, exit gracefully
		return
	}
}
