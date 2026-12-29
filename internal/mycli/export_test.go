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

// Test-only bridge exposing a few unexported internals to the external
// mycli_test package (issue #778). This keeps the production API surface small
// while letting external tests — e.g. the feature/bigquery dispatch-level
// READONLY guard test, which must live outside package mycli to avoid an import
// cycle with feature packages — drive a real Session through the guard.

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// NewSessionForTest builds a database-connected Session wired for the
// pending-transaction lifecycle (no RPCs), for external-package dispatch tests.
func NewSessionForTest(t *testing.T) *Session {
	t.Helper()
	return newSessionForLocalVarTest(t)
}

// NewReadOnlySessionForTest builds a READONLY, database-connected Session wired
// for the pending-transaction lifecycle (no RPCs), for external-package dispatch
// tests.
func NewReadOnlySessionForTest(t *testing.T) *Session {
	t.Helper()
	s := NewSessionForTest(t)
	s.systemVariables.Transaction.ReadOnly = true
	return s
}

// IsReadOnlyError reports whether err is the READONLY guard sentinel. The
// sentinel stays unexported in production; this bridge lets external tests
// assert on it.
func IsReadOnlyError(err error) bool { return errors.Is(err, errReadOnly) }

// NewSessionWithFeaturesForTest builds a database-connected Session whose
// variable registry includes the given features' variables, so external tests
// can drive enumeration surfaces (SHOW VARIABLES, completion) with real
// feature packages registered.
func NewSessionWithFeaturesForTest(t *testing.T, features ...Feature) *Session {
	t.Helper()
	s := newSessionForLocalVarTest(t)
	s.systemVariables.featureVarDefs = featureVarDefs(features)
	s.systemVariables.Registry = NewVarRegistry(s.systemVariables)
	return s
}

// InitializeSystemVariablesForTest runs the production startup initializer,
// including RESET ALL snapshot capture after flags/--set.
func InitializeSystemVariablesForTest(features ...Feature) error {
	_, err := initializeSystemVariables(&spannerOptions{
		ProjectId:  "p",
		InstanceId: "i",
		DatabaseId: "d",
	}, features...)
	return err
}

// ListVariablesForTest returns the single-value variable listing backing
// SHOW VARIABLES and fuzzy variable-name completion, for external
// enumeration-surface regression tests.
func ListVariablesForTest(s *Session) map[string]string {
	return s.systemVariables.ListVariables()
}

// ParseFlagsArgsForTest runs the same flag/TOML parser Main uses, with an
// explicit config-file list so tests never read personal configuration.
func ParseFlagsArgsForTest(args []string, installFrom string, configFiles []string, stdout, stderr io.Writer, features ...Feature) error {
	_, _, err := parseFlagsArgs(args, installFrom, configFiles, stdout, stderr, features...)
	return err
}

// ClassifyForTest reports how the READONLY guard would classify stmt:
// conditional is true when stmt is a ConditionallyMutatingStatement, and
// mutating is its runtime classification (false when not conditional). The
// marker method is unexported, so external dispatch-level tests use this bridge
// to assert the classification of statements built through the real def table.
func ClassifyForTest(stmt Statement) (conditional, mutating bool) {
	cm, ok := stmt.(ConditionallyMutatingStatement)
	if !ok {
		return false, false
	}
	return true, cm.isConditionallyMutating()
}

// SetVariableForTest sets a system variable through the session's registry
// (simple-mode parsing), for external variable round-trip tests.
func SetVariableForTest(s *Session, name, value string) error {
	return s.systemVariables.SetFromSimple(name, value)
}

// UseStatementDefsForTest temporarily replaces the process-wide client-side
// statement table so external tests can exercise feature registration through
// Cli.parseStatement (MCP execute_statement). Restored on cleanup.
func UseStatementDefsForTest(t *testing.T, defs []*StatementDef) {
	t.Helper()
	prev := activeStatementDefs
	activeStatementDefs = defs
	t.Cleanup(func() { activeStatementDefs = prev })
}

// SetupMCPClientServerForTest starts an in-memory MCP client/server pair around
// session, using the same helper as the MCP integration tests.
func SetupMCPClientServerForTest(t *testing.T, ctx context.Context, session *Session) (*mcp.ClientSession, *mcp.Server, error) {
	t.Helper()
	return setupMCPClientServer(t, ctx, session)
}

// ParseMCPStatementForTest lets feature tests inspect the exact payload before
// execution without opening a connection to an external service.
func ParseMCPStatementForTest(raw string) (Statement, error) {
	_, stmt, err := selectMCPStatement(&Cli{SystemVariables: &systemVariables{}}, raw)
	return stmt, err
}
