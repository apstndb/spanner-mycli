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
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/alecthomas/kong"
	"github.com/apstndb/spanemuboost"
	"github.com/olekukonko/tablewriter"
	"github.com/olekukonko/tablewriter/renderer"
	"github.com/olekukonko/tablewriter/tw"
	"github.com/samber/lo"
	"golang.org/x/term"
	"google.golang.org/api/option"

	"github.com/apstndb/spanner-mycli/internal/mycli/streamio"
)

const (
	defaultPrompt  = "spanner%t> "
	defaultPrompt2 = "%P%R> "
	// defaultVertexAIModel / defaultVertexAILocation moved to
	// internal/mycli/feature/llm (#778); the GEMINI feature supplies them to the
	// kong parser as help-template vars in the full variant.
	DefaultAnalyzeColumns = "Rows:{{.Rows.Total}},Exec.:{{.ExecutionSummary.NumExecutions}},Total Latency:{{.Latency}}"
)

var DefaultParsedAnalyzeColumns = lo.Must(customListToTableRenderDefs(DefaultAnalyzeColumns))

// defaultHistoryFile returns the default history file path,
// ~/.spanner_mycli_history, following the mysql/psql client convention of a
// per-user dotfile. The previous default was a predictable, shared path under
// /tmp, which is a privacy footgun on multi-user systems (#593). Falls back
// to a relative dotfile when the home directory cannot be determined.
func defaultHistoryFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".spanner_mycli_history"
	}
	return filepath.Join(home, ".spanner_mycli_history")
}

// buildVersion is set by Main() from ldflags-injected values in the root main package.
var buildVersion string

func getVersion() string {
	if buildVersion != "" {
		return buildVersion
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "(unknown)"
	}
	return info.Main.Version
}

// cliLogLevel is the process slog threshold for the CLI-owned default
// TextHandler installed in init. SetLogLevel and live LogLevelVar.Set
// mutate it without replacing the logger. Isolated systemVariables leave
// runtimeLogLevel nil so Registry.Set does not touch this value.
var cliLogLevel slog.LevelVar

func init() {
	cliLogLevel.Set(slog.LevelWarn)
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: &cliLogLevel,
	})))
}

func SetLogLevel(logLevel string) (slog.Level, error) {
	level, err := parseLogLevel(logLevel)
	if err != nil {
		return 0, err
	}
	cliLogLevel.Set(level)
	return level, nil
}

// Main is the entry point called from the root main package.
// version and installFrom are passed from main via ldflags. features are the
// optional statement families (GEMINI/BIGQUERY/CQL, in All() order) contributed
// through the registration seam (issue #778); the full binary passes all of
// them and a slim variant passes none.
func Main(version, installFrom string, features ...Feature) {
	buildVersion = version

	// Merge feature statement defs into the table every consumer iterates
	// (dispatch, HELP, --statement-help, fuzzy completion), before any of those
	// paths runs. With no features this is a copy of the core table.
	activeStatementDefs = MergedStatementDefs(features...)

	gopts, parser, err := parseFlags(installFrom, features...)

	if errors.Is(err, helpRequestedError{}) || errors.Is(err, versionRequestedError{}) {
		// exit successfully
		return
	} else if err != nil {
		var parseErr *kong.ParseError
		if errors.As(err, &parseErr) {
			writeUsageTo(parseErr.Context, parser, os.Stderr)
		}
		fmt.Fprintf(os.Stderr, "Invalid options: %v\n", err)
		os.Exit(exitCodeError)
		return
	}

	// Using the run function that returns only an error
	// and determining the exit code based on the error type using
	// the GetExitCode function in errors.go.

	if err := run(context.Background(), &gopts.Spanner, features...); err != nil {
		var exitCodeErr *ExitCodeError
		if !errors.As(err, &exitCodeErr) {
			fmt.Fprintf(os.Stderr, "%v\n", err)
		}

		os.Exit(GetExitCode(err))
		return
	}
	os.Exit(exitCodeSuccess)
}

func writeUsageTo(ctx *kong.Context, _ *kong.Kong, w io.Writer) {
	if ctx == nil {
		return
	}
	stdout := ctx.Stdout
	ctx.Stdout = w
	defer func() {
		ctx.Stdout = stdout
	}()
	if err := ctx.PrintUsage(false); err != nil {
		slog.Error("failed to print usage", "error", err)
	}
}

// run executes the main functionality of the application.
// It returns an error that may contain an exit code.
// Use GetExitCode(err) to determine the appropriate exit code.
func run(ctx context.Context, opts *spannerOptions, features ...Feature) error {
	return runWithOutput(ctx, opts, os.Stdout, features...)
}

// runWithOutput is the testable implementation of run. Help and sample-list
// text is written to stdout so tests can assert it without swapping os.Stdout
// (a process-wide global that races with t.Parallel tests).
func runWithOutput(ctx context.Context, opts *spannerOptions, stdout io.Writer, features ...Feature) error {
	if opts.StatementHelp {
		fmt.Fprint(stdout, renderClientStatementHelp(activeStatementDefs))
		return nil
	}

	if opts.SysVarsHelp {
		fmt.Fprint(stdout, renderSystemVariablesHelp(features...))
		return nil
	}

	if opts.ListSamples {
		fmt.Fprint(stdout, ListAvailableSamples())
		return nil
	}

	if err := ValidateSpannerOptions(opts); err != nil {
		return err
	}

	sysVars, err := initializeSystemVariablesContext(ctx, opts, features...)
	if err != nil {
		return err
	}
	applyMetricsRunTestSysVars(sysVars)

	var cred []byte
	if opts.Credential != "" {
		var err error
		if cred, err = readCredentialFile(opts.Credential); err != nil {
			return fmt.Errorf("failed to read the credential file: %w", err)
		}
	}

	if opts.usesEmbeddedRuntime() {
		backend := opts.embeddedRuntimeBackend()
		// Log when user provides custom values with embedded runtime
		if opts.ProjectId != "" || opts.InstanceId != "" || opts.DatabaseId != "" {
			attrs := []any{"backend", backend}
			if opts.ProjectId != "" {
				attrs = append(attrs, "project", opts.ProjectId)
			}
			if opts.InstanceId != "" {
				attrs = append(attrs, "instance", opts.InstanceId)
			}
			if opts.DatabaseId != "" {
				attrs = append(attrs, "database", opts.DatabaseId)
			}
			slog.Warn("Using embedded runtime with user-provided values", attrs...)
		}

		// Use values from sysVars (which includes defaults set in initializeSystemVariables)
		runtimeOpts := []spanemuboost.Option{
			spanemuboost.WithProjectID(sysVars.Connection.Project),
			spanemuboost.WithInstanceID(sysVars.Connection.Instance),
			spanemuboost.WithDatabaseID(sysVars.Connection.Database),
			spanemuboost.WithDatabaseDialect(sysVars.Feature.DatabaseDialect),
			spanemuboost.WithContainerCustomizers(configureTestcontainersLogger(newEmbeddedRuntimeLogger(sysVars.Config.EmbeddedLogLevel))),
		}
		if opts.EmulatorImage != "" {
			runtimeOpts = append(runtimeOpts, spanemuboost.WithContainerImage(opts.EmulatorImage))
		}

		// Detached mode should not auto-create a database.
		if opts.Detached {
			if backend == spanemuboost.BackendOmni {
				runtimeOpts = append(runtimeOpts, spanemuboost.DisableAutoConfig())
			} else {
				runtimeOpts = append(runtimeOpts, spanemuboost.EnableInstanceAutoConfigOnly())
			}
		}

		// Add platform customizer if specified
		if opts.EmulatorPlatform != "" {
			runtimeOpts = append(runtimeOpts, spanemuboost.WithContainerCustomizers(withPlatform(opts.EmulatorPlatform)))
		}

		// Load sample database if specified
		if opts.SampleDatabase != "" {
			var sample *SampleDatabase
			var err error

			// Check if it's a path to metadata file (.json, .yaml, .yml)
			if metadataFileRegex.MatchString(opts.SampleDatabase) {
				// Load from metadata file
				sample, err = loadSampleFromMetadata(opts.SampleDatabase)
				if err != nil {
					return fmt.Errorf("failed to load sample metadata: %w", err)
				}
			} else {
				// Look for built-in sample by name
				samples := discoverBuiltinSamples()
				if s, ok := samples[opts.SampleDatabase]; ok {
					sample = &s
				} else {
					return fmt.Errorf("sample database not found: %s", opts.SampleDatabase)
				}
			}

			// Use the sample's dialect
			runtimeOpts = append(runtimeOpts, spanemuboost.WithDatabaseDialect(sample.ParsedDialect))

			// Prepare URIs for batch loading
			var uris []string
			if sample.SchemaURI != "" {
				uris = append(uris, sample.SchemaURI)
			}
			if sample.DataURI != "" {
				uris = append(uris, sample.DataURI)
			}

			// Batch load all URIs efficiently (handles mixed sources)
			results, err := loadMultipleFromURIs(ctx, uris)
			if err != nil {
				return fmt.Errorf("failed to load sample database %q: %w", opts.SampleDatabase, err)
			}

			// Helper function to parse and add statements to emulator options
			addStatements := func(uri string, setupFunc func([]string) spanemuboost.Option, stmtType string) error {
				if content, ok := results[uri]; ok && len(content) > 0 {
					statements, err := ParseStatements(content, uri)
					if err != nil {
						return fmt.Errorf("failed to parse %s statements: %w", stmtType, err)
					}
					runtimeOpts = append(runtimeOpts, setupFunc(statements))
				}
				return nil
			}

			// Parse and add DDL statements
			if err := addStatements(sample.SchemaURI, spanemuboost.WithSetupDDLs, "schema"); err != nil {
				return err
			}

			// Parse and add DML statements
			if err := addStatements(sample.DataURI, spanemuboost.WithSetupRawDMLs, "data"); err != nil {
				return err
			}
		}

		embeddedRuntime, err := spanemuboost.Run(ctx, backend, runtimeOpts...)
		if err != nil {
			return fmt.Errorf("failed to start embedded %s runtime: %w", backend, err)
		}
		defer func() {
			if err := embeddedRuntime.Close(); err != nil {
				slog.Warn("failed to close embedded runtime", "backend", backend, "error", err)
			}
		}()
		sysVars.Connection.Project = embeddedRuntime.ProjectID()
		sysVars.Connection.Instance = embeddedRuntime.InstanceID()
		if databaseID := embeddedRuntime.DatabaseID(); !opts.Detached && databaseID != "" {
			sysVars.Connection.Database = databaseID
		}

		// Always detect the actual platform the container is running on
		// The --emulator-platform flag only controls what platform is requested,
		// but we want to show the actual platform in CLI_EMULATOR_PLATFORM
		runtimePlatform, err := spanemuboost.RuntimePlatform(ctx, embeddedRuntime)
		if err != nil {
			slog.Warn("failed to detect embedded runtime platform", "error", err)
			sysVars.Config.EmulatorPlatform = "unknown"
		} else {
			sysVars.Config.EmulatorPlatform = runtimePlatform
		}
		slog.Debug("Detected container platform",
			"requested", opts.EmulatorPlatform,
			"actual", sysVars.Config.EmulatorPlatform)

		// Parse container URI into host and port
		host, port, err := parseEndpoint(embeddedRuntime.URI())
		if err != nil {
			// This should not happen with a valid URI from testcontainers, but handle defensively.
			return fmt.Errorf("failed to parse embedded runtime endpoint URI %q: %w", embeddedRuntime.URI(), err)
		}
		sysVars.Config.Host, sysVars.Config.Port = host, port
		switch backend {
		case spanemuboost.BackendEmulator:
			sysVars.Config.WithoutAuthentication = true
		case spanemuboost.BackendOmni:
			sysVars.Config.EmbeddedClientOptions = append([]option.ClientOption(nil), embeddedRuntime.ClientOptions()...)
			omniClientConfig := spanemuboost.RecommendedOmniClientConfig()
			sysVars.Config.EmbeddedClientConfig = &omniClientConfig
		}
	}

	// TTY detection has been moved to StreamManager.

	// Setup output streams
	errStream := runWithOutputErrStream(os.Stderr) // Error stream is not affected by --tee

	// Determine the original output stream
	// Always use os.Stdout as the original output for actual data
	var originalOut io.Writer = os.Stdout

	// Create StreamManager for managing all input/output streams
	streamManager := streamio.NewStreamManager(os.Stdin, originalOut, errStream)
	// StreamManager will automatically detect if os.Stdout is a TTY
	if term.IsTerminal(int(os.Stdout.Fd())) {
		streamManager.SetTtyStream(os.Stdout)
	}
	sysVars.StreamManager = streamManager
	defer streamManager.Close()

	// Handle output redirection options
	if opts.Tee != "" && opts.Output != "" {
		return errors.New("cannot use both --tee and --output flags simultaneously")
	}

	// If --tee is specified, enable tee output (normal mode: both screen and file)
	if opts.Tee != "" {
		if err := streamManager.EnableTee(opts.Tee, false); err != nil {
			return err
		}
	}

	// If --output is specified, enable output redirect (silent mode: file only)
	if opts.Output != "" {
		if err := streamManager.EnableTee(opts.Output, true); err != nil {
			return err
		}
	}

	metrics, err := startSpannerMetrics(sysVars)
	if err != nil {
		return err
	}
	var traces *tracesOwner
	var cli *Cli
	defer func() {
		releaseOwnedClientsAndTelemetry(cli, metrics, traces, errStream)
	}()
	traces, err = startSpannerTraces(sysVars)
	if err != nil {
		return err
	}

	cli, err = NewCli(ctx, cred, sysVars)
	if err != nil {
		return fmt.Errorf("failed to connect to Spanner: %w", err)
	}

	// Set this default before the startup statements so that they can override it.
	if progressBarByDefault(opts, os.Stdin) {
		sysVars.Display.EnableProgressBar = true
	}

	// Startup statements run after connect and before batch/interactive input
	// or the MCP server (#353). A failure aborts with a non-zero exit, same as
	// batch mode.
	if err := cli.executeStartupSQL(ctx, collectStartupSQL(opts)); err != nil {
		return err
	}

	if opts.MCP {
		return cli.RunMCP(ctx)
	}

	input, interactive, err := determineInputAndMode(ctx, opts, os.Stdin)
	if err != nil {
		return err
	}

	switch {
	case interactive:
		return cli.RunInteractive(ctx)
	default:
		return cli.RunBatch(ctx, input)
	}
}

// renderClientStatementHelp generates a table of client-side statement help.
func renderClientStatementHelp(stmts []*clientSideStatementDef) string {
	var sb strings.Builder

	table := tablewriter.NewTable(&sb,
		tablewriter.WithRenderer(renderer.NewMarkdown()),
		tablewriter.WithHeaderAutoFormat(tw.Off),
		tablewriter.WithHeaderAlignment(tw.AlignLeft)).
		Configure(func(config *tablewriter.Config) {
		})

	table.Header([]string{"Usage", "Syntax", "Note"})

	for _, stmt := range stmts {
		for _, desc := range stmt.Descriptions {
			err := table.Append([]string{desc.Usage, "`" + strings.NewReplacer("|", `\|`).Replace(desc.Syntax) + ";`", desc.Note})
			if err != nil {
				slog.Error("tablewriter.Table.Append() failed", "err", err)
			}
		}
	}

	if err := table.Render(); err != nil {
		slog.Error("tablewriter.Table.Render() failed", "err", err)
	}

	return sb.String()
}

// renderSystemVariablesHelp generates a markdown table of all system variables
// from the variable registry. It backs the hidden --sysvars-help flag, which
// `make docs-update` uses to regenerate the reference table in
// docs/system_variables.md. Feature-contributed variables (issue #778) are
// registered too, so the generated reference documents the full binary's
// surface (the full variant is what docs-update runs).
func renderSystemVariablesHelp(features ...Feature) string {
	sysVars := newSystemVariablesWithDefaults()
	sysVars.featureVarDefs = featureVarDefs(features)
	sysVars.ensureRegistry()

	var sb strings.Builder

	table := tablewriter.NewTable(&sb,
		tablewriter.WithRenderer(renderer.NewMarkdown()),
		tablewriter.WithHeaderAutoFormat(tw.Off),
		tablewriter.WithHeaderAlignment(tw.AlignLeft))

	table.Header([]string{"Name", "Operations", "Description"})

	// Escape characters that would break markdown table cells or be eaten by
	// HTML sanitizers (e.g. literal <name> placeholders in descriptions).
	escaper := strings.NewReplacer("|", `\|`, "<", `\<`, ">", `\>`)
	for _, row := range helpVariableRows(&sysVars) {
		err := table.Append([]string{"`" + row.Name + "`", row.Operations, escaper.Replace(row.Description)})
		if err != nil {
			slog.Error("tablewriter.Table.Append() failed", "err", err)
		}
	}

	if err := table.Render(); err != nil {
		slog.Error("tablewriter.Table.Render() failed", "err", err)
	}

	return sb.String()
}
