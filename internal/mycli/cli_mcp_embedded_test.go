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

package mycli_test

import (
	"strings"
	"testing"

	"github.com/apstndb/spanner-mycli/internal/mycli"
	"github.com/apstndb/spanner-mycli/internal/mycli/feature/all"
	"github.com/apstndb/spanner-mycli/internal/mycli/feature/bigquery"
	"github.com/apstndb/spanner-mycli/internal/mycli/feature/cql"
)

func TestMCPEmbeddedPayload(t *testing.T) {
	mycli.UseStatementDefsForTest(t, mycli.MergedStatementDefs(all.All()...))
	for _, tc := range []struct {
		name, input, want string
		mutates           bool
	}{
		// Keep leading CQL payload comments for the driver. The existing
		// first-verb classifier conservatively blocks these in READONLY mode.
		{"CQL adjacent line comment", "CQL// ctx\nSELECT * FROM t;", "// ctx\nSELECT * FROM t", true},
		{"CQL adjacent comment", "CQL/* ctx */ SELECT '$$--$$' FROM t;", "/* ctx */ SELECT '$$--$$' FROM t", true},
		{"BigQuery adjacent comment", "BIGQUERY/* ctx */ SELECT 1; SELECT 2;", "/* ctx */ SELECT 1; SELECT 2", false},
		{"CQL literal", "CQL SELECT * FROM t WHERE a = 'a;b';", "SELECT * FROM t WHERE a = 'a;b'", false},
		{"CQL block", "/* audit */ CQL SELECT id FROM t WHERE name = $$a/*note*/b$$;", "SELECT id FROM t WHERE name = $$a/*note*/b$$", false},
		{"CQL line", "CQL SELECT id FROM t WHERE name = $$a--b$$;", "SELECT id FROM t WHERE name = $$a--b$$", false},
		{"CQL delimiter", "CQL SELECT id FROM t WHERE name = $$a;b$$;", "SELECT id FROM t WHERE name = $$a;b$$", false},
		{"CQL backslash", "CQL SELECT id FROM t WHERE name = 'C:\\work';", "SELECT id FROM t WHERE name = 'C:\\work'", false},
		{"CQL escaped quotes", "CQL SELECT \"a\"\";b\" FROM t WHERE name = 'O'';Reilly';", "SELECT \"a\"\";b\" FROM t WHERE name = 'O'';Reilly'", false},
		{"CQL unlogged batch", "CQL BEGIN UNLOGGED BATCH INSERT INTO t(id) VALUES (1); APPLY BATCH;", "BEGIN UNLOGGED BATCH INSERT INTO t(id) VALUES (1); APPLY BATCH", true},
		{"CQL batch", "CQL BEGIN BATCH INSERT INTO t(id) VALUES (1); INSERT INTO t(id) VALUES (2); APPLY BATCH;", "BEGIN BATCH INSERT INTO t(id) VALUES (1); INSERT INTO t(id) VALUES (2); APPLY BATCH", true},
		{"CQL comments", "CQL SELECT /* trace */ * FROM t; // done", "SELECT /* trace */ * FROM t; // done", false},
		{"BigQuery script", "/* audit */ BIGQUERY SELECT 1; SELECT 2;", "SELECT 1; SELECT 2", false},
		{"BigQuery comments", "-- note\nBIGQUERY SELECT /*trace*/ 1;", "SELECT /*trace*/ 1", false},
		{"BigQuery mutation", "; # note\nbigquery SELECT 1; DELETE FROM t WHERE TRUE;", "SELECT 1; DELETE FROM t WHERE TRUE", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := mycli.ParseMCPStatementForTest(tc.input)
			if err != nil {
				t.Fatal(err)
			}
			var got string
			switch s := stmt.(type) {
			case *bigquery.BigQueryStatement:
				got = s.SQL
			case *cql.CQLStatement:
				got = s.CQL
			default:
				t.Fatalf("unexpected statement %T", stmt)
			}
			if got != tc.want {
				t.Errorf("payload = %q, want %q", got, tc.want)
			}
			if conditional, mutates := mycli.ClassifyForTest(stmt); !conditional || mutates != tc.mutates {
				t.Errorf("conditional=%v, mutating=%v, want true, %v", conditional, mutates, tc.mutates)
			}
		})
	}
}

func TestMCPEmbeddedCommentDialects(t *testing.T) {
	mycli.UseStatementDefsForTest(t, mycli.MergedStatementDefs(all.All()...))
	// Only CQL accepts a double slash as a line comment. Do not turn
	// an invalid BigQuery command boundary into a BigQuery request.
	stmt, _ := mycli.ParseMCPStatementForTest("BIGQUERY// ctx\nSELECT 1;")
	if _, ok := stmt.(*bigquery.BigQueryStatement); ok {
		t.Fatal("accepted // as a BigQuery command separator")
	}
}

func TestMCPEmbeddedAdmission(t *testing.T) {
	mycli.UseStatementDefsForTest(t, mycli.MergedStatementDefs(all.All()...))
	for _, tc := range []struct{ input, want string }{
		{"/* audit */ BIGQUERY SELECT 1; SELECT 2;", "BigQuery project not configured"},
		{"-- lead\nBIGQUERY SELECT 1; DELETE FROM t WHERE TRUE;", "READONLY"},
		{"/* lead */ CQL DELETE FROM t WHERE id = 1;", "READONLY"},
		{"CQL SELECT * FROM t; DELETE FROM t WHERE id = 1;", "multiple statements"},
		{"CQL SELECT * FROM t; /* comment */ HELP;", "multiple statements"},
		{"HELP; BIGQUERY SELECT 1;", "multiple statements"},
		{"SET OPTIMIZER_VERSION = 'latest'; CQL SELECT * FROM t;", "multiple statements"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, isError := callMCPExecuteStatement(t, mycli.NewReadOnlySessionForTest(t), tc.input)
			if !isError || !strings.Contains(got, tc.want) {
				t.Fatalf("result %q, IsError=%v, want error containing %q", got, isError, tc.want)
			}
		})
	}
}

func TestMCPRejectInvalidCQL(t *testing.T) {
	mycli.UseStatementDefsForTest(t, mycli.MergedStatementDefs(cql.Feature()))
	for _, input := range []string{
		"CQL /* empty */ -- no query",
		"CQL SELECT x FROM t WHERE name = 'open;",
		"CQL SELECT * FROM t WHERE name = $$open;",
		"CQL SELECT /* unterminated",
		"CQL SELECT * FROM t; // note\nDELETE FROM t WHERE id = 1;",
		"CQL SELECT * FROM t; -- note\rDELETE FROM t WHERE id = 1;",
		"CQL BEGIN BATCH INSERT INTO t(id) VALUES (1);",
		"CQL BEGIN BATCH INSERT INTO t(id) VALUES (1); APPLY BATCH; DELETE FROM t WHERE id = 1;",
	} {
		if stmt, err := mycli.ParseMCPStatementForTest(input); err == nil {
			t.Errorf("accepted %q as %T", input, stmt)
		}
	}
}

func TestMCPEmbeddedFeaturesDisabled(t *testing.T) {
	mycli.UseStatementDefsForTest(t, mycli.MergedStatementDefs())
	for _, input := range []string{"CQL SELECT * FROM t;", "BIGQUERY SELECT 1; SELECT 2;"} {
		if stmt, err := mycli.ParseMCPStatementForTest(input); err == nil {
			t.Errorf("accepted %q as %T without its feature", input, stmt)
		}
	}
}
