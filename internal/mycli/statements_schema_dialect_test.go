// Copyright 2027 apstndb
// SPDX-License-Identifier: Apache-2.0

package mycli

import (
	"testing"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/apstndb/spanemuboost"
)

func TestShowTablesAndColumnsDialects(t *testing.T) {
	if testing.Short() {
		t.Skip("requires the emulator")
	}
	for _, tc := range []struct {
		dialect     databasepb.DatabaseDialect
		ddls        []string
		table       string
		namedTable  string // in the schema "shop"
		wantColumns []Row
	}{
		{
			dialect: databasepb.DatabaseDialect_GOOGLE_STANDARD_SQL,
			ddls: []string{
				"CREATE TABLE Items (Id INT64 NOT NULL, Code STRING(10), UpdatedAt TIMESTAMP OPTIONS (allow_commit_timestamp = true)) PRIMARY KEY(Id)",
				"CREATE INDEX ByCode ON Items(Code DESC)",
				"CREATE SCHEMA shop",
				"CREATE TABLE shop.Orders (Id INT64 NOT NULL) PRIMARY KEY(Id)",
			},
			table:      "Items",
			namedTable: "Orders",
			wantColumns: []Row{
				{p("Id"), p("INT64"), p("NO"), p("PRIMARY_KEY"), p("ASC"), n("NULL")},
				{p("Code"), p("STRING(10)"), p("YES"), p("INDEX"), p("DESC"), n("NULL")},
				{p("UpdatedAt"), p("TIMESTAMP"), p("YES"), n("NULL"), n("NULL"), p("allow_commit_timestamp=TRUE")},
			},
		},
		{
			dialect: databasepb.DatabaseDialect_POSTGRESQL,
			ddls: []string{
				"CREATE TABLE items (id bigint PRIMARY KEY, code varchar(10), updated_at spanner.commit_timestamp)",
				"CREATE INDEX by_code ON items(code DESC)",
				"CREATE SCHEMA shop",
				"CREATE TABLE shop.orders (id bigint PRIMARY KEY)",
			},
			table:      "items",
			namedTable: "orders",
			wantColumns: []Row{
				{p("id"), p("bigint"), p("NO"), p("PRIMARY_KEY"), p("ASC"), n("NULL")},
				{p("code"), p("character varying(10)"), p("YES"), p("INDEX"), p("DESC"), n("NULL")},
				{p("updated_at"), p("spanner.commit_timestamp"), p("YES"), n("NULL"), n("NULL"), p("allow_commit_timestamp=TRUE")},
			},
		},
	} {
		t.Run(tc.dialect.String(), func(t *testing.T) {
			_, session := initializeWithDB(t, "", tc.ddls, nil, spanemuboost.WithDatabaseDialect(tc.dialect))
			session.systemVariables.Feature.DatabaseDialect = tc.dialect
			show := func(stmt Statement) []Row {
				t.Helper()
				result, err := stmt.Execute(t.Context(), session, OperationOutput{})
				if err != nil {
					t.Fatalf("%#v: %v", stmt, err)
				}
				rows, _ := result.Body.PresentationRows()
				return rows
			}

			compareResult(t, show(&ShowColumnsStatement{Table: tc.table}), tc.wantColumns)
			compareResult(t, show(&ShowTablesStatement{Schema: "shop"}), []Row{{p(tc.namedTable)}})
			if got := len(show(&ShowTablesStatement{})); got != 1 {
				t.Errorf("SHOW TABLES returned %d rows, want 1 for the default schema", got)
			}
			if got := len(show(&ShowColumnsStatement{Schema: "shop", Table: tc.namedTable})); got != 1 {
				t.Errorf("SHOW COLUMNS returned %d rows, want 1 for the named schema", got)
			}
			if _, err := (&ShowColumnsStatement{Table: "missing"}).Execute(t.Context(), session, OperationOutput{}); err == nil {
				t.Error("SHOW COLUMNS must fail for a missing table")
			}
		})
	}
}
