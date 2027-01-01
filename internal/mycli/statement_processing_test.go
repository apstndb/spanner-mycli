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
	_ "embed"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/apstndb/gsqlutils"
	"github.com/apstndb/spanner-mycli/enums"
	planref "github.com/apstndb/spannerplan/plantree/reference"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
)

// Test helpers for statement processing

func printSectionsForTest(sections ...planref.PrintSection) *planref.PrintSections {
	return planref.NewPrintSections(sections...)
}

func testStatementWithModes(t *testing.T, input string, want Statement, skipModes []enums.ParseMode, typeCheckOnly bool) {
	t.Helper()
	modes := []enums.ParseMode{
		enums.ParseModeNoMemefish,
		enums.ParseModeFallback,
		enums.ParseModeMemefishOnly,
		enums.ParseModeUnspecified,
	}

	for _, mode := range modes {
		t.Run(lo.CoalesceOrEmpty(mode.String(), "UNSPECIFIED"), func(t *testing.T) {
			if slices.Contains(skipModes, mode) {
				t.Skipf("skip by skipParseModes")
			}

			stripped, err := gsqlutils.StripComments("", input)
			if err != nil {
				t.Fatalf("StripComments(%q) got error: %v", input, err)
			}

			got, err := BuildStatementWithCommentsWithMode(stripped, input, mode)
			if err != nil {
				t.Fatalf("BuildStatement(%q) got error: %v", input, err)
			}

			if typeCheckOnly {
				// check only type
				gotType := reflect.TypeOf(got)
				wantType := reflect.TypeOf(want)
				if gotType != wantType {
					t.Errorf("BuildStatement(%q) has invalid statement type: got = %q, but want = %q", input, gotType, wantType)
				}
			} else {
				// full comparison
				if diff := cmp.Diff(want, got, append([]cmp.Option{protocmp.Transform()}, syncProtoCmpOpts()...)...); diff != "" {
					t.Errorf("BuildStatement(%q) differ: %v", input, diff)
				}
			}
		})
	}
}

// testStatementComplete tests that the statement is parsed correctly with full comparison
func testStatementComplete(t *testing.T, input string, want Statement, skipModes []enums.ParseMode) {
	t.Helper()
	testStatementWithModes(t, input, want, skipModes, false)
}

// testStatementTypeOnly tests that the statement is parsed to the correct type (ignoring field values)
func testStatementTypeOnly(t *testing.T, input string, want Statement, skipModes []enums.ParseMode) {
	t.Helper()
	testStatementWithModes(t, input, want, skipModes, true)
}

func TestBuildStatement(t *testing.T) {
	t.Parallel()
	timestamp, err := time.Parse(time.RFC3339Nano, "2020-03-30T22:54:44.834017+09:00")
	if err != nil {
		t.Fatalf("unexpected time parse error: %v", err)
	}

	// valid tests
	for _, test := range []struct {
		desc           string
		input          string
		want           Statement
		skipLowerCase  bool
		skipParseModes []enums.ParseMode
	}{
		{
			desc:  "SELECT statement",
			input: "SELECT * FROM t1",
			want:  &SelectStatement{Query: "SELECT * FROM t1"},
		},
		{
			desc:  "SELECT statement in multiple lines",
			input: "SELECT\n*\nFROM t1",
			want:  &SelectStatement{Query: "SELECT\n*\nFROM t1"},
		},
		{
			desc:  "SELECT statement with comment",
			input: "SELECT 0x1/**/A",
			want:  &SelectStatement{Query: "SELECT 0x1/**/A"},
		},
		{
			desc:  "WITH statement",
			input: "WITH sub AS (SELECT 1) SELECT * FROM sub",
			want:  &SelectStatement{Query: "WITH sub AS (SELECT 1) SELECT * FROM sub"},
		},
		{
			// https://cloud.google.com/spanner/docs/query-syntax#statement-hints
			desc:  "SELECT statement with statement hint",
			input: "@{USE_ADDITIONAL_PARALLELISM=TRUE} SELECT * FROM t1",
			want:  &SelectStatement{Query: "@{USE_ADDITIONAL_PARALLELISM=TRUE} SELECT * FROM t1"},
		},
		{
			desc:  "Parenthesized SELECT statement",
			input: "(SELECT * FROM t1)",
			want:  &SelectStatement{Query: "(SELECT * FROM t1)"},
		},
		{
			desc:  "CREATE DATABASE statement",
			input: "CREATE DATABASE d1",
			want:  &CreateDatabaseStatement{CreateStatement: "CREATE DATABASE d1"},
		},
		{
			desc:  "CREATE DATABASE statement with extra spaces",
			input: "CREATE  DATABASE  d1",
			want:  &CreateDatabaseStatement{CreateStatement: "CREATE  DATABASE  d1"},
		},
		{
			desc:  "CREATE DATABASE statement with leading comment",
			input: "/* c */ CREATE DATABASE d1",
			want:  &CreateDatabaseStatement{CreateStatement: "/* c */ CREATE DATABASE d1"},
		},
		{
			desc:  "DROP DATABASE statement",
			input: "DROP DATABASE d1",
			want:  &DropDatabaseStatement{DatabaseId: "d1"},
		},
		{
			desc:  "DROP DATABASE statement with escaped database name",
			input: "DROP DATABASE `TABLE`",
			want:  &DropDatabaseStatement{DatabaseId: "TABLE"},
		},
		{
			desc:  "ALTER DATABASE statement",
			input: "ALTER DATABASE d1 SET OPTIONS ( version_retention_period = '7d' )",
			want:  &DdlStatement{Ddl: `ALTER DATABASE d1 SET OPTIONS ( version_retention_period = '7d' )`},
		},
		{
			desc:  "CREATE TABLE statement",
			input: "CREATE TABLE t1 (id INT64 NOT NULL) PRIMARY KEY (id)",
			want:  &DdlStatement{Ddl: "CREATE TABLE t1 (id INT64 NOT NULL) PRIMARY KEY (id)"},
		},
		{
			desc:  "RENAME TABLE statement",
			input: "RENAME TABLE t1 TO t2, t3 TO t4",
			want:  &DdlStatement{Ddl: "RENAME TABLE t1 TO t2, t3 TO t4"},
		},
		{
			desc:  "ALTER TABLE statement",
			input: "ALTER TABLE t1 ADD COLUMN name STRING(16) NOT NULL",
			want:  &DdlStatement{Ddl: "ALTER TABLE t1 ADD COLUMN name STRING(16) NOT NULL"},
		},
		{
			desc:  "DROP TABLE statement",
			input: "DROP TABLE t1",
			want:  &DdlStatement{Ddl: "DROP TABLE t1"},
		},
		{
			desc:  "CREATE INDEX statement",
			input: "CREATE INDEX idx_name ON t1 (name DESC)",
			want:  &DdlStatement{Ddl: "CREATE INDEX idx_name ON t1 (name DESC)"},
		},
		{
			desc:  "DROP INDEX statement",
			input: "DROP INDEX idx_name",
			want:  &DdlStatement{Ddl: "DROP INDEX idx_name"},
		},
		{
			desc:  "TRUNCATE TABLE statement",
			input: "TRUNCATE TABLE t1",
			want:  &TruncateTableStatement{Table: "t1"},
		},
		{
			desc:  "TRUNCATE TABLE statement with named schema",
			input: "TRUNCATE TABLE sch1.t1",
			want:  &TruncateTableStatement{Schema: "sch1", Table: "t1"},
		},
		{
			desc:  "TRUNCATE TABLE statement with quoted identifier",
			input: "TRUNCATE TABLE `order`.`order`",
			want:  &TruncateTableStatement{Schema: "order", Table: "order"},
		},
		{
			// A backquoted identifier containing a dot is a single identifier,
			// not a schema-qualified name.
			desc:  "TRUNCATE TABLE statement with quoted identifier containing a dot",
			input: "TRUNCATE TABLE `a.b`",
			want:  &TruncateTableStatement{Table: "a.b"},
		},
		{
			desc:  "DUMP TABLES statement with a single table",
			input: "DUMP TABLES t1",
			want:  &DumpTablesStatement{Tables: []tableID{{Name: "t1"}}},
		},
		{
			desc:  "DUMP TABLES statement with multiple tables",
			input: "DUMP TABLES t1, sch1.t2, `order`",
			want:  &DumpTablesStatement{Tables: []tableID{{Name: "t1"}, {Schema: "sch1", Name: "t2"}, {Name: "order"}}},
		},
		{
			desc:  "DUMP TABLES statement with a quoted identifier containing a dot",
			input: "DUMP TABLES `a.b`",
			want:  &DumpTablesStatement{Tables: []tableID{{Name: "a.b"}}},
		},
		{
			desc:          "DUMP TABLES LIKE one pattern",
			input:         "DUMP TABLES LIKE 'User%'",
			want:          &DumpTablesStatement{Selector: &dumpTableSelector{Like: []string{"User%"}}},
			skipLowerCase: true,
		},
		{
			desc:          "DUMP TABLES LIKE multiple patterns",
			input:         "DUMP TABLES LIKE 'User%', 'Tmp%'",
			want:          &DumpTablesStatement{Selector: &dumpTableSelector{Like: []string{"User%", "Tmp%"}}},
			skipLowerCase: true,
		},
		{
			desc:          "DUMP TABLES EXCEPT patterns",
			input:         "DUMP TABLES EXCEPT 'Tmp%', 'Test%'",
			want:          &DumpTablesStatement{Selector: &dumpTableSelector{Except: []string{"Tmp%", "Test%"}}},
			skipLowerCase: true,
		},
		{
			desc:          "DUMP TABLES LIKE and EXCEPT",
			input:         "DUMP TABLES LIKE 'User%' EXCEPT 'UserTest%'",
			want:          &DumpTablesStatement{Selector: &dumpTableSelector{Like: []string{"User%"}, Except: []string{"UserTest%"}}},
			skipLowerCase: true,
		},
		{
			desc:          "DUMP TABLES LIKE empty string is a real pattern",
			input:         "DUMP TABLES LIKE ''",
			want:          &DumpTablesStatement{Selector: &dumpTableSelector{Like: []string{""}}},
			skipLowerCase: true,
		},
		{
			desc:          "DUMP TABLES LIKE raw string keeps backslash",
			input:         `DUMP TABLES LIKE r'a\_b'`,
			want:          &DumpTablesStatement{Selector: &dumpTableSelector{Like: []string{`a\_b`}}},
			skipLowerCase: true,
		},
		{
			desc:          "DUMP TABLES LIKE escaped SQL string",
			input:         `DUMP TABLES LIKE 'a\\_b'`,
			want:          &DumpTablesStatement{Selector: &dumpTableSelector{Like: []string{`a\_b`}}},
			skipLowerCase: true,
		},
		{
			desc:  "DUMP TABLES quoted LIKE is an exact table name",
			input: "DUMP TABLES `LIKE`",
			want:  &DumpTablesStatement{Tables: []tableID{{Name: "LIKE"}}},
		},
		{
			desc:  "DUMP TABLES quoted EXCEPT is an exact table name",
			input: "DUMP TABLES `EXCEPT`",
			want:  &DumpTablesStatement{Tables: []tableID{{Name: "EXCEPT"}}},
		},
		{
			desc:  "CREATE VIEW statement",
			input: "CREATE VIEW t1view SQL SECURITY INVOKER AS SELECT t1.Id FROM t1",
			want:  &DdlStatement{Ddl: "CREATE VIEW t1view SQL SECURITY INVOKER AS SELECT t1.Id FROM t1"},
		},
		{
			desc:  "CREATE OR REPLACE VIEW statement",
			input: "CREATE OR REPLACE VIEW t1view SQL SECURITY INVOKER AS SELECT t1.Id FROM t1",
			want:  &DdlStatement{Ddl: "CREATE OR REPLACE VIEW t1view SQL SECURITY INVOKER AS SELECT t1.Id FROM t1"},
		},
		{
			desc:  "DROP VIEW statement",
			input: "DROP VIEW t1view",
			want:  &DdlStatement{Ddl: "DROP VIEW t1view"},
		},
		{
			desc:  "CREATE CHANGE STREAM FOR ALL statement",
			input: "CREATE CHANGE STREAM EverythingStream FOR ALL",
			want:  &DdlStatement{Ddl: "CREATE CHANGE STREAM EverythingStream FOR ALL"},
		},
		{
			desc:  "CREATE CHANGE STREAM FOR specific columns statement",
			input: "CREATE CHANGE STREAM NamesAndTitles FOR Singers(FirstName, LastName), Albums(Title)",
			want:  &DdlStatement{Ddl: "CREATE CHANGE STREAM NamesAndTitles FOR Singers(FirstName, LastName), Albums(Title)"},
		},
		{
			desc:  "ALTER CHANGE STREAM SET FOR statement",
			input: "ALTER CHANGE STREAM NamesAndAlbums SET FOR Singers(FirstName, LastName), Albums, Songs",
			want:  &DdlStatement{Ddl: "ALTER CHANGE STREAM NamesAndAlbums SET FOR Singers(FirstName, LastName), Albums, Songs"},
		},
		{
			desc:  "ALTER CHANGE STREAM SET OPTIONS statement",
			input: "ALTER CHANGE STREAM NamesAndAlbums SET OPTIONS( retention_period = '36h' )",
			want:  &DdlStatement{Ddl: `ALTER CHANGE STREAM NamesAndAlbums SET OPTIONS( retention_period = '36h' )`},
		},
		{
			desc:  "ALTER CHANGE STREAM DROP FOR ALL statement",
			input: "ALTER CHANGE STREAM MyStream DROP FOR ALL",
			want:  &DdlStatement{Ddl: "ALTER CHANGE STREAM MyStream DROP FOR ALL"},
		},
		{
			desc:  "DROP CHANGE STREAM statement",
			input: "DROP CHANGE STREAM NamesAndAlbums",
			want:  &DdlStatement{Ddl: "DROP CHANGE STREAM NamesAndAlbums"},
		},
		{
			desc:  "GRANT statement",
			input: "GRANT SELECT ON TABLE employees TO ROLE hr_rep",
			want:  &DdlStatement{Ddl: "GRANT SELECT ON TABLE employees TO ROLE hr_rep"},
		},
		{
			desc:  "REVOKE statement",
			input: "REVOKE SELECT ON TABLE employees FROM ROLE hr_rep",
			want:  &DdlStatement{Ddl: "REVOKE SELECT ON TABLE employees FROM ROLE hr_rep"},
		},
		{
			desc:  "ALTER STATISTICS statement",
			input: "ALTER STATISTICS package SET OPTIONS (allow_gc = false)",
			want:  &DdlStatement{Ddl: "ALTER STATISTICS package SET OPTIONS (allow_gc = false)"},
		},
		{
			desc:  "ANALYZE statement",
			input: "ANALYZE",
			want:  &DdlStatement{Ddl: "ANALYZE"},
		},
		{
			desc:  "INSERT statement",
			input: "INSERT INTO t1 (id, name) VALUES (1, 'yuki')",
			want:  &DmlStatement{Dml: "INSERT INTO t1 (id, name) VALUES (1, 'yuki')"},
		},
		{
			desc:  "UPDATE statement",
			input: "UPDATE t1 SET name = hello WHERE id = 1",
			want:  &DmlStatement{Dml: "UPDATE t1 SET name = hello WHERE id = 1"},
		},
		{
			desc:  "DELETE statement",
			input: "DELETE FROM t1 WHERE id = 1",
			want:  &DmlStatement{Dml: "DELETE FROM t1 WHERE id = 1"},
		},
		{
			desc:  "PARTITIONED UPDATE statement",
			input: "PARTITIONED UPDATE t1 SET name = hello WHERE id > 1",
			want:  &PartitionedDmlStatement{Dml: "UPDATE t1 SET name = hello WHERE id > 1"},
		},
		{
			desc:  "PARTITIONED UPDATE statement with statement hint",
			input: "PARTITIONED @{PDML_MAX_PARALLELISM=100} UPDATE t1 SET name = hello WHERE id > 1",
			want:  &PartitionedDmlStatement{Dml: "@{PDML_MAX_PARALLELISM=100} UPDATE t1 SET name = hello WHERE id > 1"},
		},
		{
			desc:  "PARTITIONED DELETE statement",
			input: "PARTITIONED DELETE FROM t1 WHERE id > 1",
			want:  &PartitionedDmlStatement{Dml: "DELETE FROM t1 WHERE id > 1"},
		},
		{
			desc:  "PARTITIONED DELETE statement with statement hint",
			input: "PARTITIONED @{PDML_MAX_PARALLELISM=100} DELETE FROM t1 WHERE id > 1",
			want:  &PartitionedDmlStatement{Dml: "@{PDML_MAX_PARALLELISM=100} DELETE FROM t1 WHERE id > 1"},
		},
		{
			desc:  "EXPLAIN INSERT statement",
			input: "EXPLAIN INSERT INTO t1 (id, name) VALUES (1, 'yuki')",
			want:  &ExplainStatement{Explain: "INSERT INTO t1 (id, name) VALUES (1, 'yuki')", IsDML: true},
		},
		{
			desc:  "EXPLAIN UPDATE statement",
			input: "EXPLAIN UPDATE t1 SET name = hello WHERE id = 1",
			want:  &ExplainStatement{Explain: "UPDATE t1 SET name = hello WHERE id = 1", IsDML: true},
		},
		{
			desc:  "EXPLAIN DELETE statement",
			input: "EXPLAIN DELETE FROM t1 WHERE id = 1",
			want:  &ExplainStatement{Explain: "DELETE FROM t1 WHERE id = 1", IsDML: true},
		},
		{
			desc:  "DESCRIBE DELETE statement",
			input: "DESCRIBE DELETE FROM t1 WHERE id = 1",
			want:  &DescribeStatement{Statement: "DELETE FROM t1 WHERE id = 1", IsDML: true},
		},
		{
			desc:  "EXPLAIN ANALYZE INSERT statement",
			input: "EXPLAIN ANALYZE INSERT INTO t1 (id, name) VALUES (1, 'yuki')",
			want:  &ExplainAnalyzeDmlStatement{Dml: "INSERT INTO t1 (id, name) VALUES (1, 'yuki')"},
		},
		{
			desc:  "EXPLAIN ANALYZE UPDATE statement",
			input: "EXPLAIN ANALYZE UPDATE t1 SET name = hello WHERE id = 1",
			want:  &ExplainAnalyzeDmlStatement{Dml: "UPDATE t1 SET name = hello WHERE id = 1"},
		},
		{
			desc:  "EXPLAIN ANALYZE DELETE statement",
			input: "EXPLAIN ANALYZE DELETE FROM t1 WHERE id = 1",
			want:  &ExplainAnalyzeDmlStatement{Dml: "DELETE FROM t1 WHERE id = 1"},
		},
		{
			desc:  "BEGIN statement",
			input: "BEGIN",
			want:  &BeginStatement{},
		},
		{
			desc:  "BEGIN TRANSACTION statement",
			input: "BEGIN TRANSACTION",
			want:  &BeginStatement{},
		},
		{
			desc:  "BEGIN RW statement",
			input: "BEGIN RW",
			want:  &BeginRwStatement{},
		},
		{
			desc:  "BEGIN PRIORITY statement",
			input: "BEGIN PRIORITY MEDIUM",
			want: &BeginStatement{
				Priority: sppb.RequestOptions_PRIORITY_MEDIUM,
			},
		},
		{
			desc:  "BEGIN statement with SERIALIZABLE",
			input: "BEGIN ISOLATION LEVEL SERIALIZABLE",
			want: &BeginStatement{
				IsolationLevel: sppb.TransactionOptions_SERIALIZABLE,
			},
		},
		{
			desc:  "BEGIN statement with REPEATABLE READ",
			input: "BEGIN ISOLATION LEVEL REPEATABLE READ",
			want: &BeginStatement{
				IsolationLevel: sppb.TransactionOptions_REPEATABLE_READ,
			},
		},
		{
			desc:  "BEGIN statement with REPEATABLE READ and PRIORITY",
			input: "BEGIN ISOLATION LEVEL REPEATABLE READ PRIORITY MEDIUM",
			want: &BeginStatement{
				IsolationLevel: sppb.TransactionOptions_REPEATABLE_READ,
				Priority:       sppb.RequestOptions_PRIORITY_MEDIUM,
			},
		},
		{
			desc:  "BEGIN RW PRIORITY statement",
			input: "BEGIN RW PRIORITY LOW",
			want: &BeginRwStatement{
				Priority: sppb.RequestOptions_PRIORITY_LOW,
			},
		},
		{
			desc:  "BEGIN RW statement with SERIALIZABLE",
			input: "BEGIN RW ISOLATION LEVEL SERIALIZABLE",
			want: &BeginRwStatement{
				IsolationLevel: sppb.TransactionOptions_SERIALIZABLE,
			},
		},
		{
			desc:  "BEGIN RW statement with REPEATABLE READ",
			input: "BEGIN RW ISOLATION LEVEL REPEATABLE READ",
			want: &BeginRwStatement{
				IsolationLevel: sppb.TransactionOptions_REPEATABLE_READ,
			},
		},
		{
			desc:  "BEGIN RW statement with REPEATABLE READ and PRIORITY",
			input: "BEGIN RW ISOLATION LEVEL REPEATABLE READ PRIORITY MEDIUM",
			want: &BeginRwStatement{
				IsolationLevel: sppb.TransactionOptions_REPEATABLE_READ,
				Priority:       sppb.RequestOptions_PRIORITY_MEDIUM,
			},
		},
		{
			desc:  "BEGIN RO statement",
			input: "BEGIN RO",
			want:  &BeginRoStatement{TimestampBoundType: timestampBoundUnspecified},
		},
		{
			desc:  "BEGIN RO staleness statement",
			input: "BEGIN RO 10",
			want:  &BeginRoStatement{Staleness: 10 * time.Second, TimestampBoundType: exactStaleness},
		},
		{
			desc:          "BEGIN RO read timestamp statement",
			input:         `BEGIN RO "2020-03-30T22:54:44.834017+09:00"`,
			want:          &BeginRoStatement{Timestamp: timestamp, TimestampBoundType: readTimestamp},
			skipLowerCase: true,
		},
		{
			desc:  "BEGIN RO PRIORITY statement",
			input: "BEGIN RO PRIORITY LOW",
			want:  &BeginRoStatement{TimestampBoundType: timestampBoundUnspecified, Priority: sppb.RequestOptions_PRIORITY_LOW},
		},
		{
			desc:  "BEGIN RO staleness with PRIORITY statement",
			input: "BEGIN RO 10 PRIORITY HIGH",
			want: &BeginRoStatement{
				Staleness:          10 * time.Second,
				TimestampBoundType: exactStaleness,
				Priority:           sppb.RequestOptions_PRIORITY_HIGH,
			},
		},
		{
			desc:  "SET TRANSACTION READ ONLY statement",
			input: "SET TRANSACTION READ ONLY",
			want:  &SetTransactionStatement{IsReadOnly: true},
		},
		{
			desc:  "SET TRANSACTION READ WRITE statement",
			input: "SET TRANSACTION READ WRITE",
			want:  &SetTransactionStatement{IsReadOnly: false},
		},
		{
			desc:  "SHOW TRANSACTION ISOLATION LEVEL statement",
			input: "SHOW TRANSACTION ISOLATION LEVEL",
			want:  &ShowTransactionStatement{Kind: showTransactionIsolationLevel},
		},
		{
			desc:  "SHOW TRANSACTION READ ONLY statement",
			input: "SHOW TRANSACTION READ ONLY",
			want:  &ShowTransactionStatement{Kind: showTransactionReadOnly},
		},
		{
			desc:  "COMMIT statement",
			input: "COMMIT",
			want:  &CommitStatement{},
		},
		{
			desc:  "COMMIT TRANSACTION statement",
			input: "COMMIT TRANSACTION",
			want:  &CommitStatement{},
		},
		{
			desc:  "ROLLBACK statement",
			input: "ROLLBACK",
			want:  &RollbackStatement{},
		},
		{
			desc:  "ROLLBACK TRANSACTION statement",
			input: "ROLLBACK TRANSACTION",
			want:  &RollbackStatement{},
		},
		{
			desc:  "SAVEPOINT statement",
			input: "SAVEPOINT keep",
			want:  &SavepointStatement{Name: "keep"},
		},
		{
			desc:          "SAVEPOINT quoted identifier preserves case",
			input:         "SAVEPOINT `KeepMe`",
			want:          &SavepointStatement{Name: "KeepMe"},
			skipLowerCase: true,
		},
		{
			desc:  "ROLLBACK TO statement",
			input: "ROLLBACK TO keep",
			want:  &RollbackToSavepointStatement{Name: "keep"},
		},
		{
			desc:  "ROLLBACK TO SAVEPOINT statement",
			input: "ROLLBACK TO SAVEPOINT keep",
			want:  &RollbackToSavepointStatement{Name: "keep"},
		},
		{
			desc:  "ROLLBACK TRANSACTION TO SAVEPOINT statement",
			input: "ROLLBACK TRANSACTION TO SAVEPOINT keep",
			want:  &RollbackToSavepointStatement{Name: "keep"},
		},
		{
			desc:  "RELEASE statement",
			input: "RELEASE keep",
			want:  &ReleaseSavepointStatement{Name: "keep"},
		},
		{
			desc:  "RELEASE SAVEPOINT statement",
			input: "RELEASE SAVEPOINT keep",
			want:  &ReleaseSavepointStatement{Name: "keep"},
		},
		{
			desc:  "CLOSE statement",
			input: "CLOSE",
			want:  &RollbackStatement{},
		},
		{
			desc:  "CLOSE TRANSACTION statement",
			input: "CLOSE TRANSACTION",
			want:  &RollbackStatement{},
		},
		{
			desc:  "EXIT statement",
			input: "EXIT",
			want:  &ExitStatement{},
		},
		{
			desc:  "USE statement",
			input: "USE database2",
			want:  &UseStatement{Database: "database2"},
		},
		{
			desc:  "USE statement with quoted identifier",
			input: "USE `my-database`",
			want:  &UseStatement{Database: "my-database"},
		},
		{
			desc:  "USE statement with role",
			input: "USE database2 ROLE role2",
			want:  &UseStatement{Database: "database2", Role: "role2"},
		},
		{
			desc:  "USE statement with quoted identifier",
			input: "USE `my-database` ROLE `my-role`",
			want:  &UseStatement{Database: "my-database", Role: "my-role"},
		},
		{
			desc:  "SHOW DATABASES statement",
			input: "SHOW DATABASES",
			want:  &ShowDatabasesStatement{},
		},
		{
			desc:  "SHOW CREATE TABLE statement",
			input: "SHOW CREATE TABLE t1",
			want:  &ShowCreateStatement{ObjectType: "TABLE", Name: "t1"},
		},
		{
			desc:  "SHOW CREATE TABLE statement with a named schema",
			input: "SHOW CREATE TABLE sch1.t1",
			want:  &ShowCreateStatement{ObjectType: "TABLE", Schema: "sch1", Name: "t1"},
		},
		{
			desc:  "SHOW CREATE TABLE statement with quoted identifier",
			input: "SHOW CREATE TABLE `TABLE`",
			want:  &ShowCreateStatement{ObjectType: "TABLE", Name: "TABLE"},
		},
		{
			// A backquoted identifier containing a dot is a single identifier,
			// not a schema-qualified name.
			desc:  "SHOW CREATE TABLE statement with quoted identifier containing a dot",
			input: "SHOW CREATE TABLE `a.b`",
			want:  &ShowCreateStatement{ObjectType: "TABLE", Name: "a.b"},
		},
		{
			desc:  "SHOW CREATE INDEX statement",
			input: "SHOW CREATE INDEX t1ByCol ",
			want:  &ShowCreateStatement{ObjectType: "INDEX", Name: "t1ByCol"},
		},
		{
			desc:  "SHOW CREATE INDEX statement with a named schema",
			input: "SHOW CREATE INDEX sch1.t1ByCol",
			want:  &ShowCreateStatement{ObjectType: "INDEX", Schema: "sch1", Name: "t1ByCol"},
		},
		{
			desc:  "SHOW TABLES statement",
			input: "SHOW TABLES",
			want:  &ShowTablesStatement{},
		},
		{
			desc:  "SHOW TABLES statement with schema",
			input: "SHOW TABLES sch1",
			want:  &ShowTablesStatement{Schema: "sch1"},
		},
		{
			desc:  "SHOW TABLES statement with quoted schema",
			input: "SHOW TABLES `sch1`",
			want:  &ShowTablesStatement{Schema: "sch1"},
		},
		{
			desc:  "SHOW CHANGE STREAMS statement",
			input: "SHOW CHANGE STREAMS",
			want:  &ShowChangeStreamsStatement{},
		},
		{
			desc:  "SHOW CHANGE STREAMS statement lowercase",
			input: "show change streams",
			want:  &ShowChangeStreamsStatement{},
		},
		{
			desc:  "SHOW CREATE CHANGE STREAM statement",
			input: "SHOW CREATE CHANGE STREAM MyStream",
			want:  &ShowCreateStatement{ObjectType: "CHANGE STREAM", Name: "MyStream"},
		},
		{
			desc:  "SHOW CREATE CHANGE STREAM statement with a named schema",
			input: "SHOW CREATE CHANGE STREAM sch1.MyStream",
			want:  &ShowCreateStatement{ObjectType: "CHANGE STREAM", Schema: "sch1", Name: "MyStream"},
		},
		{
			desc:  "DESCRIBE CHANGE STREAM remains result-shape DESCRIBE",
			input: "DESCRIBE CHANGE STREAM MyStream",
			want:  &DescribeStatement{Statement: "CHANGE STREAM MyStream"},
		},
		{
			desc:  "SHOW INDEX statement",
			input: "SHOW INDEX FROM t1",
			want:  &ShowIndexStatement{Table: "t1"},
		},
		{
			desc:  "SHOW INDEX statement with a named schema",
			input: "SHOW INDEX FROM sch1.t1",
			want:  &ShowIndexStatement{Schema: "sch1", Table: "t1"},
		},
		{
			desc:  "SHOW INDEXES statement",
			input: "SHOW INDEXES FROM t1",
			want:  &ShowIndexStatement{Table: "t1"},
		},
		{
			desc:  "SHOW INDEX statement with quoted identifier",
			input: "SHOW INDEX FROM `TABLE`",
			want:  &ShowIndexStatement{Table: "TABLE"},
		},
		{
			desc:  "SHOW KEYS statement",
			input: "SHOW KEYS FROM t1",
			want:  &ShowIndexStatement{Table: "t1"},
		},
		{
			desc:  "SHOW COLUMNS statement",
			input: "SHOW COLUMNS FROM t1",
			want:  &ShowColumnsStatement{Table: "t1"},
		},
		{
			desc:  "SHOW COLUMNS statement with a named schema",
			input: "SHOW COLUMNS FROM sch1.t1",
			want:  &ShowColumnsStatement{Schema: "sch1", Table: "t1"},
		},
		{
			desc:  "SHOW COLUMNS statement with quoted identifier",
			input: "SHOW COLUMNS FROM `TABLE`",
			want:  &ShowColumnsStatement{Table: "TABLE"},
		},
		{
			desc:  "SHOW FOREIGN KEYS with an unqualified table",
			input: "SHOW FOREIGN KEYS FROM t1",
			want:  &ShowForeignKeysStatement{Table: "t1"},
		},
		{
			desc:  "SHOW FOREIGN KEYS with a quoted qualified table",
			input: "SHOW FOREIGN KEYS FROM `sch1`.`TABLE`",
			want:  &ShowForeignKeysStatement{Schema: "sch1", Table: "TABLE"},
		},
		{
			desc:  "SHOW SCHEMA UPDATE OPERATIONS statement",
			input: "SHOW SCHEMA UPDATE OPERATIONS",
			want:  &ShowSchemaUpdateOperations{},
		},
		{
			desc:  "SHOW OPERATION statement with operation ID (default ASYNC)",
			input: "SHOW OPERATION auto_op_123456789",
			want:  &ShowOperationStatement{OperationId: "auto_op_123456789", Mode: "ASYNC"},
		},
		{
			desc:  "SHOW OPERATION statement with quoted operation ID",
			input: "SHOW OPERATION 'auto_op_123456789'",
			want:  &ShowOperationStatement{OperationId: "auto_op_123456789", Mode: "ASYNC"},
		},
		{
			desc:  "SHOW OPERATION statement with full operation name",
			input: "SHOW OPERATION 'projects/my-project/instances/my-instance/databases/my-db/operations/auto_op_123456789'",
			want:  &ShowOperationStatement{OperationId: "projects/my-project/instances/my-instance/databases/my-db/operations/auto_op_123456789", Mode: "ASYNC"},
		},
		{
			desc:  "SHOW OPERATION statement with explicit ASYNC mode",
			input: "SHOW OPERATION 'auto_op_123456789' ASYNC",
			want:  &ShowOperationStatement{OperationId: "auto_op_123456789", Mode: "ASYNC"},
		},
		{
			desc:  "SHOW OPERATION statement with SYNC mode",
			input: "SHOW OPERATION 'auto_op_123456789' SYNC",
			want:  &ShowOperationStatement{OperationId: "auto_op_123456789", Mode: "SYNC"},
		},
		{
			desc:  "SHOW OPERATION statement with case insensitive mode",
			input: "SHOW OPERATION 'auto_op_123456789' sync",
			want:  &ShowOperationStatement{OperationId: "auto_op_123456789", Mode: "SYNC"},
		},
		{
			desc:  "EXPLAIN SELECT statement",
			input: "EXPLAIN SELECT * FROM t1",
			want:  &ExplainStatement{Explain: "SELECT * FROM t1"},
		},
		{
			desc:  "EXPLAIN SELECT statement with statement hint",
			input: "EXPLAIN @{OPTIMIZER_VERSION=latest} SELECT * FROM t1",
			want:  &ExplainStatement{Explain: "@{OPTIMIZER_VERSION=latest} SELECT * FROM t1"},
		},
		{
			desc:  "EXPLAIN SELECT statement with WITH",
			input: "EXPLAIN WITH t1 AS (SELECT 1) SELECT * FROM t1",
			want:  &ExplainStatement{Explain: "WITH t1 AS (SELECT 1) SELECT * FROM t1"},
		},
		{
			desc:           "GRAPH statement",
			input:          "GRAPH FinGraph MATCH (n) RETURN LABELS(n) AS label, n.id",
			want:           &SelectStatement{Query: "GRAPH FinGraph MATCH (n) RETURN LABELS(n) AS label, n.id"},
			skipParseModes: []enums.ParseMode{enums.ParseModeMemefishOnly},
		},
		{
			desc: "EXPORT DATA Spanner Graph algorithm statement",
			input: `EXPORT DATA OPTIONS (
  format = "CLOUD_SPANNER",
  table = "Account",
  write_mode = 'update_ignore_all'
) AS
GRAPH FinGraph
CALL PageRank() YIELD node, score
RETURN node.id, score AS page_rank`,
			want: &ExportDataStatement{SQL: `EXPORT DATA OPTIONS (
  format = "CLOUD_SPANNER",
  table = "Account",
  write_mode = 'update_ignore_all'
) AS
GRAPH FinGraph
CALL PageRank() YIELD node, score
RETURN node.id, score AS page_rank`},
			skipParseModes: []enums.ParseMode{enums.ParseModeMemefishOnly},
		},
		{
			desc:  "EXPLAIN GRAPH statement",
			input: "EXPLAIN GRAPH FinGraph MATCH (n) RETURN LABELS(n) AS label, n.id",
			want:  &ExplainStatement{Explain: "GRAPH FinGraph MATCH (n) RETURN LABELS(n) AS label, n.id"},
		},
		{
			desc:  "EXPLAIN ANALYZE GRAPH statement",
			input: "EXPLAIN ANALYZE GRAPH FinGraph MATCH (n) RETURN LABELS(n) AS label, n.id",
			want:  &ExplainAnalyzeStatement{Query: "GRAPH FinGraph MATCH (n) RETURN LABELS(n) AS label, n.id"},
		},
		{
			desc:  "EXPLAIN SELECT statement with FORMAT=COMPACT WIDTH",
			input: "EXPLAIN FORMAT=COMPACT WIDTH=50 SELECT * FROM t1",
			want:  &ExplainStatement{Explain: "SELECT * FROM t1", Format: enums.ExplainFormatCompact, Width: 50},
		},
		{
			desc:  "EXPLAIN SELECT statement with FORMAT=COMPACT",
			input: "EXPLAIN FORMAT=COMPACT SELECT * FROM t1",
			want:  &ExplainStatement{Explain: "SELECT * FROM t1", Format: enums.ExplainFormatCompact},
		},
		{
			desc:  "EXPLAIN SELECT statement with WIDTH",
			input: "EXPLAIN WIDTH=50 SELECT * FROM t1",
			want:  &ExplainStatement{Explain: "SELECT * FROM t1", Width: 50},
		},
		{
			desc:  "EXPLAIN SELECT statement with PRINT sections",
			input: "EXPLAIN PRINT=ordering,aggregate SELECT * FROM t1",
			want: &ExplainStatement{
				Explain:       "SELECT * FROM t1",
				PrintSections: printSectionsForTest(planref.PrintOrdering, planref.PrintAggregate),
			},
		},
		{
			desc:  "EXPLAIN SELECT statement with PRINT preset",
			input: "EXPLAIN PRINT=enhanced SELECT * FROM t1",
			want: &ExplainStatement{
				Explain:       "SELECT * FROM t1",
				PrintSections: printSectionsForTest(planref.PrintPredicates, planref.PrintOrdering, planref.PrintAggregate),
			},
		},
		{
			desc:  "EXPLAIN SELECT statement with PRINT none preset",
			input: "EXPLAIN PRINT=none SELECT * FROM t1",
			want: &ExplainStatement{
				Explain:       "SELECT * FROM t1",
				PrintSections: printSectionsForTest(),
			},
		},
		{
			desc:  "EXPLAIN SELECT statement with empty PRINT sections",
			input: "EXPLAIN PRINT= SELECT * FROM t1",
			want: &ExplainStatement{
				Explain:       "SELECT * FROM t1",
				PrintSections: printSectionsForTest(),
			},
		},
		{
			desc:  "EXPLAIN ANALYZE SELECT statement with FORMAT=COMPACT WIDTH",
			input: "EXPLAIN ANALYZE FORMAT=COMPACT WIDTH=50 SELECT * FROM t1",
			want:  &ExplainAnalyzeStatement{Query: "SELECT * FROM t1", Format: enums.ExplainFormatCompact, Width: 50},
		},
		{
			desc:  "EXPLAIN ANALYZE SELECT statement with FORMAT=COMPACT WIDTH",
			input: "EXPLAIN ANALYZE FORMAT=COMPACT WIDTH=50 DELETE t1 WHERE FALSE",
			want:  &ExplainAnalyzeDmlStatement{Dml: "DELETE t1 WHERE FALSE", Format: enums.ExplainFormatCompact, Width: 50},
		},
		{
			desc:  "EXPLAIN ANALYZE LAST QUERY",
			input: "EXPLAIN ANALYZE LAST QUERY",
			want:  &ExplainLastQueryStatement{Analyze: true},
		},
		{
			desc:  "EXPLAIN ANALYZE LAST QUERY with options",
			input: "EXPLAIN ANALYZE FORMAT=COMPACT WIDTH=50 LAST QUERY",
			want:  &ExplainLastQueryStatement{Analyze: true, Format: enums.ExplainFormatCompact, Width: 50},
		},
		{
			desc:  "EXPLAIN LAST QUERY",
			input: "EXPLAIN LAST QUERY",
			want:  &ExplainLastQueryStatement{},
		},
		{
			desc:  "EXPLAIN LAST QUERY with options",
			input: "EXPLAIN FORMAT=COMPACT WIDTH=50 LAST QUERY",
			want:  &ExplainLastQueryStatement{Format: enums.ExplainFormatCompact, Width: 50},
		},
		{
			desc:  "EXPLAIN LAST QUERY with options",
			input: "EXPLAIN LAST QUERY FORMAT=COMPACT WIDTH=50",
			want:  &ExplainLastQueryStatement{Format: enums.ExplainFormatCompact, Width: 50},
		},
		{
			desc:  "EXPLAIN LAST QUERY with PRINT sections",
			input: "EXPLAIN PRINT=full LAST QUERY",
			want: &ExplainLastQueryStatement{
				PrintSections: printSectionsForTest(planref.PrintFull),
			},
		},
		{
			desc:  "SHOW PLAN NODE",
			input: "SHOW PLAN NODE 42",
			want:  &ShowPlanNodeStatement{NodeID: 42},
		},
		{
			desc:  "SHOW LAST QUERY PLAN",
			input: "SHOW LAST QUERY PLAN",
			want:  &ShowLastQueryPlanStatement{},
		},
		{
			desc:  "SHOW LAST QUERY PLAN WITH STATS",
			input: "SHOW LAST QUERY PLAN WITH STATS",
			want:  &ShowLastQueryPlanStatement{WithStats: true},
		},
		{
			desc:  "SHOW LAST QUERY PLAN INTO path",
			input: "SHOW LAST QUERY PLAN INTO /tmp/plan.json",
			want:  &ShowLastQueryPlanStatement{IntoPath: "/tmp/plan.json"},
		},
		{
			desc:  "SHOW LAST QUERY PLAN WITH STATS INTO path",
			input: "SHOW LAST QUERY PLAN WITH STATS INTO ./out/plan.json",
			want:  &ShowLastQueryPlanStatement{WithStats: true, IntoPath: "./out/plan.json"},
		},
		{
			desc:  "SHOW LAST QUERY PLAN INTO double-quoted path",
			input: `SHOW LAST QUERY PLAN INTO "/tmp/query plans/plan.yaml"`,
			want:  &ShowLastQueryPlanStatement{IntoPath: "/tmp/query plans/plan.yaml"},
		},
		{
			desc:  "SHOW LAST QUERY PLAN WITH STATS INTO shell-escaped path",
			input: `SHOW LAST QUERY PLAN WITH STATS INTO ./query\ plans/stats.yml`,
			want:  &ShowLastQueryPlanStatement{WithStats: true, IntoPath: "./query plans/stats.yml"},
		},
		{
			desc:  "SHOW LAST QUERY PLAN INTO unquoted Windows path",
			input: `SHOW LAST QUERY PLAN INTO C:\tmp\plan.yaml`,
			want:  &ShowLastQueryPlanStatement{IntoPath: `C:\tmp\plan.yaml`},
		},
		{
			desc:  "SHOW LAST QUERY PLAN INTO unquoted literal-backslash path",
			input: `SHOW LAST QUERY PLAN INTO foo\bar.json`,
			want:  &ShowLastQueryPlanStatement{IntoPath: `foo\bar.json`},
		},
		{
			desc:  "DESCRIBE SELECT statement",
			input: "DESCRIBE SELECT * FROM t1",
			want:  &DescribeStatement{Statement: "SELECT * FROM t1"},
		},
		{
			desc:  "Stored system procedures",
			input: `CALL cancel_query("1234567890123456789")`,
			want:  &SelectStatement{Query: `CALL cancel_query("1234567890123456789")`},
		},
		{
			desc:  "EXPLAIN Stored system procedures",
			input: `EXPLAIN CALL cancel_query("1234567890123456789")`,
			want:  &ExplainStatement{Explain: `CALL cancel_query("1234567890123456789")`},
		},
		{
			desc:  "EXPLAIN ANALYZE Stored system procedures",
			input: `EXPLAIN ANALYZE CALL cancel_query("1234567890123456789")`,
			want:  &ExplainAnalyzeStatement{Query: `CALL cancel_query("1234567890123456789")`},
		},
		{
			desc:  "PARTITION statement",
			input: `PARTITION SELECT * FROM Singers`,
			want:  &PartitionStatement{SQL: `SELECT * FROM Singers`},
		},
		{
			desc:  "TRY PARTITIONED QUERY statement",
			input: `TRY PARTITIONED QUERY SELECT * FROM Singers`,
			want:  &TryPartitionedQueryStatement{SQL: `SELECT * FROM Singers`},
		},
		{
			desc:  "RUN PARTITIONED QUERY statement",
			input: `RUN PARTITIONED QUERY SELECT * FROM Singers`,
			want:  &RunPartitionedQueryStatement{SQL: `SELECT * FROM Singers`},
		},
		{
			desc:  "RUN PARTITION statement",
			input: `RUN PARTITION '123456789'`,
			want:  &RunPartitionStatement{Token: `123456789`},
		},
		{
			desc: "ADD SPLIT POINTS statement with EXPIRED AT",
			input: `
ADD SPLIT POINTS EXPIRED AT "2020-01-01T00:00:00Z"
TABLE Singers (42)
INDEX SingersByFirstLastName ("John", "Doe")
INDEX SingersByFirstLastName ("Mary", "Sue") TableKey (12)
`,
			// timestamp literal can't be lower
			skipLowerCase: true,
			want: &AddSplitPointsStatement{
				SplitPoints: []*databasepb.SplitPoints{
					{
						Table:      "Singers",
						ExpireTime: timestamppb.New(time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)),
						Keys: []*databasepb.SplitPoints_Key{
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("42")}}},
						},
					},
					{
						Index:      "SingersByFirstLastName",
						ExpireTime: timestamppb.New(time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)),
						Keys: []*databasepb.SplitPoints_Key{
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("John"), structpb.NewStringValue("Doe")}}},
						},
					},
					{
						Index:      "SingersByFirstLastName",
						ExpireTime: timestamppb.New(time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)),
						Keys: []*databasepb.SplitPoints_Key{
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("Mary"), structpb.NewStringValue("Sue")}}},
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("12")}}},
						},
					},
				},
			},
		},
		{
			desc:  "ADD SPLIT POINTS statement without EXPIRED AT with FQN",
			input: "ADD SPLIT POINTS TABLE `order`.`Order` (42)",
			want: &AddSplitPointsStatement{
				SplitPoints: []*databasepb.SplitPoints{
					{
						Table:      "order.Order",
						ExpireTime: nil,
						Keys: []*databasepb.SplitPoints_Key{
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("42")}}},
						},
					},
				},
			},
		},
		{
			desc: "ADD SPLIT POINTS statement with composite keys and TableKey",
			input: `ADD SPLIT POINTS
TABLE TableD (0, '7ef9db22-d0e5-6041-8937-4bc6a7ef9db2')
INDEX IndexXYZ ('8762203435012030000', NULL, NULL)
INDEX IndexABC (0, '2020-06-18T17:24:53Z', '2020-06-18T17:24:53Z') TableKey (123, 'ab,c')`,
			want: &AddSplitPointsStatement{
				SplitPoints: []*databasepb.SplitPoints{
					{
						Table: "TableD",
						Keys: []*databasepb.SplitPoints_Key{
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("0"), structpb.NewStringValue("7ef9db22-d0e5-6041-8937-4bc6a7ef9db2")}}},
						},
					},
					{
						Index: "IndexXYZ",
						Keys: []*databasepb.SplitPoints_Key{
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("8762203435012030000"), structpb.NewNullValue(), structpb.NewNullValue()}}},
						},
					},
					{
						Index: "IndexABC",
						Keys: []*databasepb.SplitPoints_Key{
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("0"), structpb.NewStringValue("2020-06-18T17:24:53Z"), structpb.NewStringValue("2020-06-18T17:24:53Z")}}},
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("123"), structpb.NewStringValue("ab,c")}}},
						},
					},
				},
			},
		},
		{
			desc: "DROP SPLIT POINTS statement",
			input: `
DROP SPLIT POINTS
INDEX SingersByFirstLastName ("John", "Doe")
INDEX SingersByFirstLastName ("Mary", "Sue") TableKey (12)
TABLE Singers (42)
`,
			want: &AddSplitPointsStatement{
				SplitPoints: []*databasepb.SplitPoints{
					{
						Index:      "SingersByFirstLastName",
						ExpireTime: &timestamppb.Timestamp{},
						Keys: []*databasepb.SplitPoints_Key{
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("John"), structpb.NewStringValue("Doe")}}},
						},
					},
					{
						Index:      "SingersByFirstLastName",
						ExpireTime: &timestamppb.Timestamp{},
						Keys: []*databasepb.SplitPoints_Key{
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("Mary"), structpb.NewStringValue("Sue")}}},
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("12")}}},
						},
					},
					{
						Table:      "Singers",
						ExpireTime: &timestamppb.Timestamp{},
						Keys: []*databasepb.SplitPoints_Key{
							{KeyParts: &structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("42")}}},
						},
					},
				},
			},
		},
		{
			desc:  "SHOW SPLIT POINTS statement",
			input: `SHOW SPLIT POINTS`,
			want:  &ShowSplitPointsStatement{},
		},
		{
			desc:  "SHOW LOCAL PROTO statement",
			input: `SHOW LOCAL PROTO`,
			want:  &ShowLocalProtoStatement{},
		},
		{
			desc:  "SHOW REMOTE PROTO statement",
			input: `SHOW REMOTE PROTO`,
			want:  &ShowRemoteProtoStatement{},
		},
		{
			desc:  "PULL REMOTE PROTO ALL",
			input: `PULL REMOTE PROTO ALL`,
			want:  &PullRemoteProtoStatement{All: true},
		},
		{
			desc:  "PULL REMOTE PROTO single type",
			input: `PULL REMOTE PROTO examples.shipping.Order`,
			want:  &PullRemoteProtoStatement{Names: sliceOf("examples.shipping.Order")},
		},
		{
			desc:  "PULL REMOTE PROTO quoted type",
			input: "PULL REMOTE PROTO `examples.shipping.Order`",
			want:  &PullRemoteProtoStatement{Names: sliceOf("examples.shipping.Order")},
		},
		{
			desc:  "PULL REMOTE PROTO type list with duplicates",
			input: "PULL REMOTE PROTO (examples.shipping.Order, examples.`Customer`, examples.shipping.Order)",
			want:  &PullRemoteProtoStatement{Names: sliceOf("examples.shipping.Order", "examples.Customer")},
		},
		{
			desc:  "SYNC PROTO BUNDLE UPSERT statement",
			input: "SYNC PROTO BUNDLE UPSERT (examples.ProtoType, examples.`EscapedType`, `examples.EscapedPath`)",
			want: &SyncProtoStatement{
				UpsertPaths: sliceOf("examples.ProtoType", "examples.EscapedType", `examples.EscapedPath`),
				clauses:     []syncProtoClause{{paths: sliceOf("examples.ProtoType", "examples.EscapedType", `examples.EscapedPath`)}},
			},
		},
		{
			desc:  "SYNC PROTO BUNDLE DELETE statement",
			input: "SYNC PROTO BUNDLE DELETE (examples.ProtoType, examples.`EscapedType`, `examples.EscapedPath`)",
			want: &SyncProtoStatement{
				DeletePaths: sliceOf("examples.ProtoType", "examples.EscapedType", `examples.EscapedPath`),
				clauses:     []syncProtoClause{{delete: true, paths: sliceOf("examples.ProtoType", "examples.EscapedType", `examples.EscapedPath`)}},
			},
		},
		{
			desc:  "SYNC PROTO BUNDLE UPSERT statement with single path",
			input: "SYNC PROTO BUNDLE UPSERT (examples.EnumType)",
			want: &SyncProtoStatement{
				UpsertPaths: sliceOf("examples.EnumType"),
				clauses:     []syncProtoClause{{paths: sliceOf("examples.EnumType")}},
			},
		},
		{
			desc:  "SYNC PROTO BUNDLE UPSERT then DELETE",
			input: "SYNC PROTO BUNDLE UPSERT (examples.EnumType) DELETE (examples.ProtoType)",
			want: &SyncProtoStatement{
				UpsertPaths: sliceOf("examples.EnumType"),
				DeletePaths: sliceOf("examples.ProtoType"),
				clauses: []syncProtoClause{
					{paths: sliceOf("examples.EnumType")},
					{delete: true, paths: sliceOf("examples.ProtoType")},
				},
			},
		},
		{
			desc:  "SYNC PROTO BUNDLE DELETE then UPSERT",
			input: "SYNC PROTO BUNDLE DELETE (examples.ProtoType) UPSERT (examples.EnumType)",
			want: &SyncProtoStatement{
				UpsertPaths: sliceOf("examples.EnumType"),
				DeletePaths: sliceOf("examples.ProtoType"),
				clauses: []syncProtoClause{
					{delete: true, paths: sliceOf("examples.ProtoType")},
					{paths: sliceOf("examples.EnumType")},
				},
			},
		},
		{
			desc:  "SYNC PROTO BUNDLE mixed quoted names",
			input: "SYNC PROTO BUNDLE UPSERT (examples.`EscapedType`) DELETE (`examples.EscapedPath`)",
			want: &SyncProtoStatement{
				UpsertPaths: sliceOf("examples.EscapedType"),
				DeletePaths: sliceOf(`examples.EscapedPath`),
				clauses: []syncProtoClause{
					{paths: sliceOf("examples.EscapedType")},
					{delete: true, paths: sliceOf(`examples.EscapedPath`)},
				},
			},
		},
		{
			desc:  "SYNC PROTO BUNDLE mixed with comment",
			input: "SYNC PROTO BUNDLE UPSERT /*c*/ (examples.EnumType) DELETE (examples.ProtoType)",
			want: &SyncProtoStatement{
				UpsertPaths: sliceOf("examples.EnumType"),
				DeletePaths: sliceOf("examples.ProtoType"),
				clauses: []syncProtoClause{
					{paths: sliceOf("examples.EnumType")},
					{delete: true, paths: sliceOf("examples.ProtoType")},
				},
			},
		},
		{
			desc:  "SYNC PROTO BUNDLE repeated same-kind clauses",
			input: "SYNC PROTO BUNDLE UPSERT (examples.A) UPSERT (examples.B)",
			want: &SyncProtoStatement{
				UpsertPaths: sliceOf("examples.A", "examples.B"),
				clauses: []syncProtoClause{
					{paths: sliceOf("examples.A")},
					{paths: sliceOf("examples.B")},
				},
			},
		},
		{
			desc:  "SYNC PROTO BUNDLE intra-list duplicates keep first occurrence",
			input: "SYNC PROTO BUNDLE DELETE (examples.A, examples.B, examples.A)",
			want: &SyncProtoStatement{
				DeletePaths: sliceOf("examples.A", "examples.B"),
				clauses:     []syncProtoClause{{delete: true, paths: sliceOf("examples.A", "examples.B", "examples.A")}},
			},
		},
		{
			desc:  "SYNC PROTO BUNDLE empty args",
			input: "SYNC PROTO BUNDLE",
			want:  &SyncProtoStatement{},
		},
		{
			desc:  "SYNC PROTO BUNDLE RECURSIVE UPSERT",
			input: "SYNC PROTO BUNDLE RECURSIVE UPSERT (examples.shipping.Order)",
			want: &SyncProtoStatement{
				UpsertPaths: sliceOf("examples.shipping.Order"),
				clauses:     []syncProtoClause{{recursive: true, paths: sliceOf("examples.shipping.Order")}},
			},
		},
		{
			desc:  "SYNC PROTO BUNDLE mixed RECURSIVE and plain UPSERT",
			input: "SYNC PROTO BUNDLE UPSERT (examples.A) RECURSIVE UPSERT (examples.B)",
			want: &SyncProtoStatement{
				UpsertPaths: sliceOf("examples.A", "examples.B"),
				clauses: []syncProtoClause{
					{paths: sliceOf("examples.A")},
					{recursive: true, paths: sliceOf("examples.B")},
				},
			},
		},
		{
			desc:  "SET statement",
			input: `SET OPTIMIZER_VERSION = "3"`,
			want:  &SetStatement{VarName: "OPTIMIZER_VERSION", Value: `"3"`},
		},
		{
			desc:  "SET += statement",
			input: `SET PROTO_DESCRIPTORS_FILE_PATH += "./message_descriptors.pb"`,
			want:  &SetAddStatement{VarName: "PROTO_DESCRIPTORS_FILE_PATH", Value: `"./message_descriptors.pb"`},
		},
		{
			// Without spaces around +=, the generic SET <name> = <value>
			// definition must not swallow the "+" into the variable name.
			desc:  "SET ADD statement without spaces around operator",
			input: `SET PROTO_DESCRIPTORS_FILE_PATH+="./message_descriptors.pb"`,
			want:  &SetAddStatement{VarName: "PROTO_DESCRIPTORS_FILE_PATH", Value: `"./message_descriptors.pb"`},
		},
		{
			desc:  "RESET ALL statement",
			input: `RESET ALL`,
			want:  &ResetAllStatement{},
		},
		{
			desc:  "RESET single variable statement",
			input: `RESET CLI_VERBOSE`,
			want:  &ResetStatement{VarName: "CLI_VERBOSE"},
		},
		{
			desc:  "RESET single variable lowercase",
			input: `reset cli_verbose`,
			want:  &ResetStatement{VarName: "cli_verbose"},
		},
		{
			desc:  "SET LOCAL statement",
			input: `SET LOCAL OPTIMIZER_VERSION = "3"`,
			want:  &SetLocalStatement{VarName: "OPTIMIZER_VERSION", Value: `"3"`},
		},
		{
			desc:  "SET statement with variable named LOCAL is not SET LOCAL",
			input: `SET LOCAL = "3"`,
			want:  &SetStatement{VarName: "LOCAL", Value: `"3"`},
		},
		{
			desc:  "SHOW VARIABLE statement",
			input: `SHOW VARIABLE OPTIMIZER_VERSION`,
			want:  &ShowVariableStatement{VarName: "OPTIMIZER_VERSION"},
		},
		{
			desc:  "SHOW VARIABLES statement",
			input: `SHOW VARIABLES`,
			want:  &ShowVariablesStatement{},
		},
		{
			desc:  "SET PARAM type statement",
			input: `SET PARAM string_type STRING`,
			want:  &SetParamTypeStatement{Name: "string_type", Type: "STRING"},
		},
		{
			desc:  "SET PARAM value statement",
			input: `SET PARAM bytes_value = b"foo"`,
			want:  &SetParamValueStatement{Name: "bytes_value", Value: `b"foo"`},
		},
		{
			desc:  "SHOW PARAMS statement",
			input: `SHOW PARAMS`,
			want:  &ShowParamsStatement{},
		},
		{
			desc:  "SHOW PARAM statement",
			input: `sHoW pArAm MyParam`,
			want:  &ShowParamStatement{Name: "MyParam"},
		},
		{
			desc:  "UNSET PARAM statement",
			input: `UNSET PARAM my_param`,
			want:  &UnsetParamStatement{Name: "my_param"},
		},
		{
			desc:  "SHOW DDLS statement",
			input: `SHOW DDLS`,
			want:  &ShowDdlsStatement{},
		},
		{
			desc:  "START BATCH DDL statement",
			input: `START BATCH DDL`,
			want:  &StartBatchStatement{Mode: batchModeDDL},
		},
		{
			desc:  "START BATCH DML statement",
			input: `START BATCH DML`,
			want:  &StartBatchStatement{Mode: batchModeDML},
		},
		{
			desc:  "ABORT BATCH statement",
			input: `ABORT BATCH`,
			want:  &AbortBatchStatement{},
		},
		{
			desc:  "ABORT BATCH statement",
			input: `ABORT BATCH TRANSACTION`,
			want:  &AbortBatchStatement{},
		},
		{
			desc:  "RUN BATCH statement",
			input: `RUN BATCH`,
			want:  &RunBatchStatement{},
		},
		{
			desc:  "SHOW QUERY PROFILES statement",
			input: `SHOW QUERY PROFILES`,
			want:  &ShowQueryProfilesStatement{},
		},
		{
			desc:  "SHOW QUERY PROFILE statement",
			input: `SHOW QUERY PROFILE 123456789`,
			want: &ShowQueryProfileStatement{
				Fprint: 123456789,
			},
		},
		{
			desc:  "MUTATE INSERT statement",
			input: `MUTATE MutationTest INSERT STRUCT(1 AS PK)`,
			want: &MutateStatement{
				Table:     "MutationTest",
				Operation: "INSERT",
				Body:      "STRUCT(1 AS PK)",
			},
		},
		{
			desc:  "MUTATE UPDATE statement",
			input: `MUTATE MutationTest UPDATE STRUCT(1 AS PK)`,
			want: &MutateStatement{
				Table:     "MutationTest",
				Operation: "UPDATE",
				Body:      "STRUCT(1 AS PK)",
			},
		},
		{
			desc:  "MUTATE REPLACE statement",
			input: `MUTATE MutationTest REPLACE STRUCT(1 AS PK)`,
			want: &MutateStatement{
				Table:     "MutationTest",
				Operation: "REPLACE",
				Body:      "STRUCT(1 AS PK)",
			},
		},
		{
			desc:  "MUTATE INSERT_OR_UPDATE statement",
			input: `MUTATE MutationTest INSERT_OR_UPDATE STRUCT(1 AS PK)`,
			want: &MutateStatement{
				Table:     "MutationTest",
				Operation: "INSERT_OR_UPDATE",
				Body:      "STRUCT(1 AS PK)",
			},
		},
		{
			desc:  "MUTATE DELETE statement",
			input: `MUTATE MutationTest DELETE ALL`,
			want: &MutateStatement{
				Table:     "MutationTest",
				Operation: "DELETE",
				Body:      "ALL",
			},
		},
		{
			desc:  "SHOW HISTORY statement",
			input: `SHOW HISTORY`,
			want:  &ShowHistoryStatement{},
		},
		{
			desc:  "SHOW HISTORY LIMIT statement",
			input: `SHOW HISTORY LIMIT 10`,
			want:  &ShowHistoryStatement{Limit: 10},
		},
		{
			desc:  "HELP statement",
			input: `HELP`,
			want:  &HelpStatement{},
		},
		{
			desc:  "HELP VARIABLES statement",
			input: `HELP VARIABLES`,
			want:  &HelpVariablesStatement{},
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			testStatementComplete(t, test.input, test.want, test.skipParseModes)
		})

		// Test lowercase version
		t.Run("Lower "+test.desc, func(t *testing.T) {
			if test.skipLowerCase {
				t.Skip("skip by skipLowerCase")
			}
			input := strings.ToLower(test.input)
			testStatementTypeOnly(t, input, test.want, test.skipParseModes)
		})
	}
}

func TestNativeStatementKindMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		desc  string
		input string
		want  Statement
	}{
		{
			desc:  "SELECT query",
			input: "SELECT * FROM t1",
			want:  &SelectStatement{Query: "SELECT * FROM t1"},
		},
		{
			desc:  "SELECT with leading comment",
			input: "/* c */ SELECT * FROM t1",
			want:  &SelectStatement{Query: "/* c */ SELECT * FROM t1"},
		},
		{
			desc:  "SELECT with statement hint",
			input: "@{USE_ADDITIONAL_PARALLELISM=TRUE} SELECT * FROM t1",
			want:  &SelectStatement{Query: "@{USE_ADDITIONAL_PARALLELISM=TRUE} SELECT * FROM t1"},
		},
		{
			desc:  "INSERT DML",
			input: "INSERT INTO t1 (id, name) VALUES (1, 'yuki')",
			want:  &DmlStatement{Dml: "INSERT INTO t1 (id, name) VALUES (1, 'yuki')"},
		},
		{
			desc:  "UPDATE DML",
			input: "UPDATE t1 SET name = hello WHERE id = 1",
			want:  &DmlStatement{Dml: "UPDATE t1 SET name = hello WHERE id = 1"},
		},
		{
			desc:  "DELETE DML",
			input: "DELETE FROM t1 WHERE id = 1",
			want:  &DmlStatement{Dml: "DELETE FROM t1 WHERE id = 1"},
		},
		{
			desc:  "ordinary DDL",
			input: "CREATE TABLE t1 (id INT64 NOT NULL) PRIMARY KEY (id)",
			want:  &DdlStatement{Ddl: "CREATE TABLE t1 (id INT64 NOT NULL) PRIMARY KEY (id)"},
		},
		{
			desc:  "CREATE DATABASE",
			input: "CREATE DATABASE d1",
			want:  &CreateDatabaseStatement{CreateStatement: "CREATE DATABASE d1"},
		},
		{
			desc:  "CREATE DATABASE extra spaces",
			input: "CREATE  DATABASE  d1",
			want:  &CreateDatabaseStatement{CreateStatement: "CREATE  DATABASE  d1"},
		},
		{
			desc:  "CREATE DATABASE lowercase",
			input: "create database d1",
			want:  &CreateDatabaseStatement{CreateStatement: "create database d1"},
		},
		{
			desc:  "CREATE DATABASE leading comment",
			input: "/* c */ CREATE DATABASE d1",
			want:  &CreateDatabaseStatement{CreateStatement: "/* c */ CREATE DATABASE d1"},
		},
		{
			desc:  "CALL ExecuteSQL",
			input: `CALL cancel_query("1234567890123456789")`,
			want:  &SelectStatement{Query: `CALL cancel_query("1234567890123456789")`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			stripped, err := gsqlutils.StripComments("", tt.input)
			if err != nil {
				t.Fatalf("StripComments(%q) error: %v", tt.input, err)
			}

			sem, err := BuildNativeStatementMemefish(stripped, tt.input)
			if err != nil {
				t.Fatalf("BuildNativeStatementMemefish(%q) error: %v", tt.input, err)
			}
			lex, err := BuildNativeStatementLexical(stripped, tt.input)
			if err != nil {
				t.Fatalf("BuildNativeStatementLexical(%q) error: %v", tt.input, err)
			}

			if diff := cmp.Diff(tt.want, sem); diff != "" {
				t.Errorf("semantic mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.want, lex); diff != "" {
				t.Errorf("lexical mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestNativeStatementKindMapping_ExportDataLexical(t *testing.T) {
	t.Parallel()
	const input = `EXPORT DATA OPTIONS (format = 'CLOUD_SPANNER', table = 'Account') AS SELECT 1`
	stripped, err := gsqlutils.StripComments("", input)
	if err != nil {
		t.Fatalf("StripComments(%q) error: %v", input, err)
	}

	lex, err := BuildNativeStatementLexical(stripped, input)
	if err != nil {
		t.Fatalf("BuildNativeStatementLexical(%q) error: %v", input, err)
	}
	want := &ExportDataStatement{SQL: input}
	if diff := cmp.Diff(want, lex); diff != "" {
		t.Errorf("lexical EXPORT DATA mismatch (-want +got):\n%s", diff)
	}

	_, err = BuildNativeStatementMemefish(stripped, input)
	if err == nil {
		t.Fatal("BuildNativeStatementMemefish(EXPORT DATA) expected parse error, got nil")
	}
	if errors.Is(err, errStatementNotMatched) {
		t.Fatalf("BuildNativeStatementMemefish(EXPORT DATA) wrapped errStatementNotMatched: %v", err)
	}
}

func TestNativeStatementKindMapping_UnsupportedSemantic(t *testing.T) {
	t.Parallel()
	const input = "GRAPH FinGraph MATCH (n) RETURN LABELS(n) AS label, n.id"
	stripped, err := gsqlutils.StripComments("", input)
	if err != nil {
		t.Fatalf("StripComments(%q) error: %v", input, err)
	}

	_, err = BuildNativeStatementMemefish(stripped, input)
	if err == nil {
		t.Fatal("BuildNativeStatementMemefish(GRAPH) expected error, got nil")
	}
	if !errors.Is(err, errStatementNotMatched) {
		t.Fatalf("BuildNativeStatementMemefish(GRAPH) error=%v, want errStatementNotMatched", err)
	}
	if !strings.Contains(err.Error(), "unknown memefish statement") {
		t.Fatalf("BuildNativeStatementMemefish(GRAPH) error=%q, want unknown memefish statement", err)
	}

	lex, err := BuildNativeStatementLexical(stripped, input)
	if err != nil {
		t.Fatalf("BuildNativeStatementLexical(GRAPH) error: %v", err)
	}
	want := &SelectStatement{Query: input}
	if diff := cmp.Diff(want, lex); diff != "" {
		t.Errorf("lexical GRAPH mismatch (-want +got):\n%s", diff)
	}
}

func TestNativeStatementKindMapping_LexicalInvalid(t *testing.T) {
	t.Parallel()
	const input = "FOO BAR"
	stripped, err := gsqlutils.StripComments("", input)
	if err != nil {
		t.Fatalf("StripComments(%q) error: %v", input, err)
	}

	_, err = BuildNativeStatementLexical(stripped, input)
	if err == nil {
		t.Fatal("BuildNativeStatementLexical(FOO BAR) expected error, got nil")
	}
	if errors.Is(err, errStatementNotMatched) {
		t.Fatalf("BuildNativeStatementLexical(FOO BAR) wrapped errStatementNotMatched: %v", err)
	}
	if !strings.Contains(err.Error(), "unknown statement with first token") {
		t.Fatalf("BuildNativeStatementLexical(FOO BAR) error=%q, want unknown-first-token error", err)
	}
}

func TestNativeStatementKindMapping_CreateDatabaseHint(t *testing.T) {
	t.Parallel()
	const input = "@{foo=1} CREATE DATABASE d1"
	stripped, err := gsqlutils.StripComments("", input)
	if err != nil {
		t.Fatalf("StripComments(%q) error: %v", input, err)
	}

	_, err = BuildNativeStatementMemefish(stripped, input)
	if err == nil {
		t.Fatal("BuildNativeStatementMemefish(hinted CREATE DATABASE) expected parse error, got nil")
	}
	if errors.Is(err, errStatementNotMatched) {
		t.Fatalf("BuildNativeStatementMemefish(hinted CREATE DATABASE) wrapped errStatementNotMatched: %v", err)
	}

	lex, err := BuildNativeStatementLexical(stripped, input)
	if err != nil {
		t.Fatalf("BuildNativeStatementLexical(hinted CREATE DATABASE) error: %v", err)
	}
	want := &DdlStatement{Ddl: input}
	if diff := cmp.Diff(want, lex); diff != "" {
		t.Errorf("lexical hinted CREATE DATABASE mismatch (-want +got):\n%s", diff)
	}
}

func TestBuildStatement_InvalidCase(t *testing.T) {
	t.Parallel()
	invalidInputs := []string{
		"FOO BAR",
		"SELEC T FROM t1",
		"BEGIN PRIORITY CRITICAL",
		"SAVEPOINT",
		"SAVEPOINT a.b",
		"SAVEPOINT 'keep'",
		"SAVEPOINT keep leftover",
		"ROLLBACK TO",
		"RELEASE",
		"EXPLAIN FORMAT= SELECT * FROM t1",
		"EXPLAIN FORMAT SELECT * FROM t1",
		"EXPLAIN WIDTH= SELECT * FROM t1",
		"EXPLAIN WIDTH SELECT * FROM t1",
		"BEGIN RO foo",
		"SHOW TRANSACTION",
		"SHOW TRANSACTION ISOLATION",
		"SHOW TRANSACTION ISOLATION LEVEL leftover",
		"SHOW TRANSACTION READ ONLY leftover",
		"SHOW TRANSACTION DEFERRABLE",
		"SHOW TRANSACTION READ WRITE",
		"SHOW TRANSACTION FOO",
		// SHOW TABLES takes a bare schema name; a MySQL-style FROM clause
		// previously misparsed as schema "FROM foo" and returned an empty result.
		"SHOW TABLES FROM foo",
		"SHOW CHANGE STREAMS leftover",
		"SHOW CHANGE STREAMS sch1",
		"SHOW CHANGE STREAM",
		// Object names are limited to [<schema>.]<name>.
		"SHOW CREATE TABLE a.b.c",
		"SHOW COLUMNS FROM a.b.c",
		"SHOW FOREIGN KEYS FROM a.b.c",
		"SHOW FOREIGN KEYS FROM t1 t2",
		"SHOW INDEX FROM t1 t2",
		"TRUNCATE TABLE t1, t2",
		// Empty elements in the table list previously produced an empty list,
		// which DUMP TABLES treated as "dump the whole database".
		"DUMP TABLES ,",
		"DUMP TABLES t1,",
		"DUMP TABLES t1,,t2",
		"DUMP TABLES a.b.c",
		"DUMP TABLES LIKE",
		"DUMP TABLES EXCEPT",
		"DUMP TABLES LIKE 'User%',",
		"DUMP TABLES LIKE 'User%' EXCEPT",
		"DUMP TABLES LIKE 'User%' leftover",
		"DUMP TABLES EXCEPT 'Tmp%' LIKE 'User%'",
		"DUMP TABLES LIKE Users",
		"DUMP TABLES LIKE User%",
		"DUMP TABLES t1 LIKE 'User%'",
		"DUMP TABLES LIKE 'User%' t1",
		// PARAM is a statement keyword; previously fell through to generic SET
		// as a variable named PARAM.
		"SET PARAM=1",
		"SET PARAM = 1",
		// Truncated split-point entries reach EOF where an identifier is required.
		"ADD SPLIT POINTS TABLE",
		"DROP SPLIT POINTS INDEX",
		"SYNC PROTO BUNDLE UPSERT '",
		"SYNC PROTO BUNDLE UPSERT ()",
		"SYNC PROTO BUNDLE DELETE ()",
		"SYNC PROTO BUNDLE UPSERT (examples.A) leftover",
		"SYNC PROTO BUNDLE UPSERT (examples.A) DELETE (examples.B); extra",
		"SYNC PROTO BUNDLE UPSERT (examples.A) DELETE (examples.A)",
		"SYNC PROTO BUNDLE DELETE (examples.A) UPSERT (examples.A)",
		"SYNC PROTO BUNDLE UPSERT (examples.A) DELETE (",
		"SYNC PROTO BUNDLE RECURSIVE DELETE (examples.A)",
		"SYNC PROTO BUNDLE RECURSIVE",
		"SYNC PROTO BUNDLE UPSERT (examples.A) RECURSIVE",
		"PULL REMOTE PROTO",
		"PULL REMOTE PROTO ()",
		"PULL REMOTE PROTO ALL leftover",
		"PULL REMOTE PROTO (examples.A) leftover",
		"PULL REMOTE PROTO examples.A leftover",
		"PULL REMOTE PROTO (",
		`SHOW LAST QUERY PLAN INTO "unterminated`,
		"SHOW LAST QUERY PLAN INTO two paths.json",
		`SHOW LAST QUERY PLAN INTO ""`,
		"SHOW HISTORY LIMIT 0",
	}

	for _, input := range invalidInputs {
		t.Run(input, func(t *testing.T) {
			got, err := BuildStatement(input)
			if err == nil {
				t.Errorf("BuildStatement(%q) = %#v, but want error", input, got)
			}
		})
	}
}

func TestBuildStatement_BeginRoInvalidTimestampValue(t *testing.T) {
	t.Parallel()

	_, err := BuildStatement("BEGIN RO foo")
	if err == nil {
		t.Fatal("BuildStatement(BEGIN RO foo) expected error, but got nil")
	}
	if !strings.Contains(err.Error(), "failed to parse as RFC3339 timestamp") {
		t.Fatalf("BuildStatement(BEGIN RO foo) error=%q, want RFC3339 parse failure", err)
	}
	if !strings.Contains(err.Error(), "seconds staleness") {
		t.Fatalf("BuildStatement(BEGIN RO foo) error=%q, want seconds staleness parse failure", err)
	}
}

func TestIsCreateDDL(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		desc       string
		ddl        string
		objectType string
		schema     string
		table      string
		want       bool
	}{
		{
			desc:       "unique null-filtered index",
			ddl:        "CREATE UNIQUE NULL_FILTERED INDEX i1 ON t1(c1)",
			objectType: "INDEX",
			table:      "i1",
			want:       true,
		},
		{
			desc:       "unique index",
			ddl:        "CREATE UNIQUE INDEX i1 ON t1(c1)",
			objectType: "INDEX",
			table:      "i1",
			want:       true,
		},
		{
			desc:       "null-filtered index",
			ddl:        "CREATE NULL_FILTERED INDEX i1 ON t1(c1)",
			objectType: "INDEX",
			table:      "i1",
			want:       true,
		},
		{
			desc:       "exact match",
			ddl:        "CREATE TABLE t1 (\n",
			objectType: "TABLE",
			table:      "t1",
			want:       true,
		},
		{
			desc:       "given table is prefix of DDL's table",
			ddl:        "CREATE TABLE t12 (\n",
			objectType: "TABLE",
			table:      "t1",
			want:       false,
		},
		{
			desc:       "DDL's table is prefix of given table",
			ddl:        "CREATE TABLE t1 (\n",
			objectType: "TABLE",
			table:      "t12",
			want:       false,
		},
		{
			desc:       "given table has reserved word",
			ddl:        "CREATE TABLE `create` (\n",
			objectType: "TABLE",
			table:      "create",
			want:       true,
		},
		{
			desc:       "given table is regular expression",
			ddl:        "CREATE TABLE t1 (\n",
			objectType: "TABLE",
			table:      `..`,
			want:       false,
		},
		{
			desc:       "given table is invalid regular expression",
			ddl:        "CREATE TABLE t1 (\n",
			objectType: "TABLE",
			table:      `[\]`,
			want:       false,
		},
		{
			desc:       "match with schema",
			ddl:        "CREATE TABLE sch1.t1 (\n",
			objectType: "TABLE",
			schema:     "sch1",
			table:      "t1",
			want:       true,
		},
		{
			desc:       "given schema is regular expression",
			ddl:        "CREATE TABLE sch1.t1 (\n",
			objectType: "TABLE",
			schema:     `....`,
			table:      "t1",
			want:       false,
		},
		{
			desc:       "given schema is invalid regular expression",
			ddl:        "CREATE TABLE sch1.t1 (\n",
			objectType: "TABLE",
			schema:     `[\]`,
			table:      "t1",
			want:       false,
		},
	} {
		t.Run(tt.desc, func(t *testing.T) {
			if got := isCreateDDL(tt.ddl, tt.objectType, tt.schema, tt.table); got != tt.want {
				t.Errorf("isCreateDDL(%q, %q, %q) = %v, but want %v", tt.ddl, tt.objectType, tt.table, got, tt.want)
			}
		})
	}
}

func TestParseSchemaAndName(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		desc    string
		input   string
		schema  string
		table   string
		wantErr bool
	}{
		{
			desc:   "raw table",
			input:  "table",
			schema: "",
			table:  "table",
		},
		{
			desc:   "quoted table",
			input:  "`table`",
			schema: "",
			table:  "table",
		},
		{
			desc:   "table with surrounding whitespace",
			input:  " table ",
			schema: "",
			table:  "table",
		},
		{
			desc:   "FQN",
			input:  "schema.table",
			schema: "schema",
			table:  "table",
		},
		{
			desc:   "FQN with spaces",
			input:  "schema . table",
			schema: "schema",
			table:  "table",
		},
		{
			desc:   "FQN, both schema and table are quoted",
			input:  "`schema`.`table`",
			schema: "schema",
			table:  "table",
		},
		{
			desc:   "FQN with spaces, both schema and table are quoted",
			input:  "`schema` . `table`",
			schema: "schema",
			table:  "table",
		},
		{
			desc:   "FQN, only schema is quoted",
			input:  "`schema`.table",
			schema: "schema",
			table:  "table",
		},
		{
			desc:   "FQN with spaces, only schema is quoted",
			input:  "`schema` . table",
			schema: "schema",
			table:  "table",
		},
		{
			desc:   "FQN, only table is quoted",
			input:  "schema.`table`",
			schema: "schema",
			table:  "table",
		},
		{
			desc:   "FQN with spaces, only table is quoted",
			input:  "schema . `table`",
			schema: "schema",
			table:  "table",
		},
		{
			// GoogleSQL quoted identifier semantics: a backquoted identifier
			// containing a dot is a single identifier, not a path.
			// (Previously misparsed by cutting at the first dot.)
			desc:   "quoted identifier containing a dot",
			input:  "`schema.table`",
			schema: "",
			table:  "schema.table",
		},
		{
			desc:   "reserved word as unquoted table name",
			input:  "order",
			schema: "",
			table:  "order",
		},
		{
			desc:    "empty input",
			input:   "",
			wantErr: true,
		},
		{
			desc:    "trailing garbage after name",
			input:   "table extra",
			wantErr: true,
		},
		{
			desc:    "three components",
			input:   "a.b.c",
			wantErr: true,
		},
		{
			desc:    "doubled dot",
			input:   "a..b",
			wantErr: true,
		},
		{
			desc:    "trailing dot",
			input:   "a.",
			wantErr: true,
		},
		{
			desc:    "comma-separated names",
			input:   "a,b",
			wantErr: true,
		},
		{
			desc:    "non-identifier token",
			input:   "123abc",
			wantErr: true,
		},
	} {
		t.Run(tt.desc, func(t *testing.T) {
			schema, table, err := parseSchemaAndName(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseSchemaAndName(%q) = (%v, %v), but want error", tt.input, schema, table)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSchemaAndName(%q) got error: %v", tt.input, err)
			}
			if schema != tt.schema || table != tt.table {
				t.Errorf("parseSchemaAndName(%q) = (%v, %v), but want (%v, %v)", tt.input, schema, table, tt.schema, tt.table)
			}
		})
	}
}

func TestParseTableNameList(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		desc    string
		input   string
		want    []string
		wantErr bool
	}{
		{
			desc:  "single table",
			input: "t1",
			want:  []string{"t1"},
		},
		{
			desc:  "multiple tables",
			input: "t1, t2,t3",
			want:  []string{"t1", "t2", "t3"},
		},
		{
			desc:  "qualified and quoted tables",
			input: "sch1.t1, `order`, `sch2`.`t2`",
			want:  []string{"sch1.t1", "order", "sch2.t2"},
		},
		{
			desc:  "quoted identifier containing a dot",
			input: "`a.b`",
			want:  []string{"a.b"},
		},
		{
			desc:    "empty input",
			input:   "",
			wantErr: true,
		},
		{
			desc:    "lone comma",
			input:   ",",
			wantErr: true,
		},
		{
			desc:    "leading comma",
			input:   ",t1",
			wantErr: true,
		},
		{
			desc:    "trailing comma",
			input:   "t1,",
			wantErr: true,
		},
		{
			desc:    "doubled comma",
			input:   "t1,,t2",
			wantErr: true,
		},
		{
			desc:    "missing comma between tables",
			input:   "t1 t2",
			wantErr: true,
		},
		{
			desc:    "three-component path",
			input:   "a.b.c",
			wantErr: true,
		},
	} {
		t.Run(tt.desc, func(t *testing.T) {
			got, err := parseTableNameList(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseTableNameList(%q) = %v, but want error", tt.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseTableNameList(%q) got error: %v", tt.input, err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("parseTableNameList(%q) differ: %v", tt.input, diff)
			}
		})
	}
}

//go:embed testdata/protos/order_descriptors.pb
var orderDescriptorsContent []byte

var orderFds = lo.Must(decodeMessage[descriptorpb.FileDescriptorSet, *descriptorpb.FileDescriptorSet](orderDescriptorsContent))

var twoTypeFds = &descriptorpb.FileDescriptorSet{
	File: []*descriptorpb.FileDescriptorProto{{
		Name:    proto.String("two.proto"),
		Package: proto.String("pkg"),
		Syntax:  proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("Old")},
			{Name: proto.String("Keep")},
		},
	}},
}

var oneTypeFds = &descriptorpb.FileDescriptorSet{
	File: []*descriptorpb.FileDescriptorProto{{
		Name:    proto.String("one.proto"),
		Package: proto.String("pkg"),
		Syntax:  proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("Old")},
		},
	}},
}

func decodeMessage[T any, PT interface {
	*T
	proto.Message
}](b []byte) (PT, error) {
	var result T
	var pt PT = &result

	err := proto.Unmarshal(b, pt)
	return pt, err
}

func TestComposeProtoBundleDDLs(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		desc        string
		fds         *descriptorpb.FileDescriptorSet
		upsertPaths []string
		deletePaths []string
		want        []string
	}{
		{
			desc:        "non-empty fds and empty input",
			fds:         orderFds,
			upsertPaths: nil,
			deletePaths: nil,
			want:        nil,
		},
		{
			desc:        "nil fds and empty input",
			fds:         nil,
			upsertPaths: nil,
			deletePaths: nil,
			want:        nil,
		},
		{
			desc: "empty fds and empty input",
			fds:  &descriptorpb.FileDescriptorSet{},
			want: nil,
		},
		{
			desc:        "UPSERT existing type",
			fds:         orderFds,
			upsertPaths: sliceOf("examples.shipping.Order"),
			want:        sliceOf("ALTER PROTO BUNDLE UPDATE (examples.shipping.`Order`)"),
		},
		{
			desc:        "UPSERT non-existing type",
			fds:         orderFds,
			upsertPaths: sliceOf("examples.UnknownType"),
			want:        sliceOf("ALTER PROTO BUNDLE INSERT (examples.UnknownType)"),
		},
		{
			desc:        "DELETE existing type",
			fds:         orderFds,
			deletePaths: sliceOf("examples.shipping.Order"),
			want:        sliceOf("ALTER PROTO BUNDLE DELETE (examples.shipping.`Order`)"),
		},
		{
			desc:        "DELETE non-existing type",
			fds:         orderFds,
			deletePaths: sliceOf("examples.UnknownType"),
			want:        nil,
		},
		{
			desc:        "Mixed UPSERT, DELETE",
			fds:         orderFds,
			upsertPaths: sliceOf("examples.shipping.Order", "examples.UnknownType"),
			deletePaths: sliceOf("examples.shipping.OrderHistory"),
			want:        sliceOf("ALTER PROTO BUNDLE INSERT (examples.UnknownType) UPDATE (examples.shipping.`Order`) DELETE (examples.shipping.OrderHistory)"),
		},
		{
			desc:        "duplicate DELETE of one type does not DROP remaining types",
			fds:         twoTypeFds,
			deletePaths: sliceOf("pkg.Old", "pkg.Old"),
			want:        sliceOf("ALTER PROTO BUNDLE DELETE (pkg.Old)"),
		},
		{
			desc:        "unique DELETE of one type among two",
			fds:         twoTypeFds,
			deletePaths: sliceOf("pkg.Old"),
			want:        sliceOf("ALTER PROTO BUNDLE DELETE (pkg.Old)"),
		},
		{
			desc:        "duplicate DELETE of the last remaining type is DROP",
			fds:         oneTypeFds,
			deletePaths: sliceOf("pkg.Old", "pkg.Old"),
			want:        sliceOf("DROP PROTO BUNDLE"),
		},
	} {
		got := composeProtoBundleDDLs(tt.fds, tt.upsertPaths, tt.deletePaths)
		if diff := cmp.Diff(tt.want, got); diff != "" {
			t.Errorf("composeProtoBundleDDLs() mismatch (-want +got):\n%s", diff)
		}
	}
}
