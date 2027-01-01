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
	"strings"
	"testing"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
)

// Every statement kind sends the session's request settings and uses
// STATEMENT_TAG once.
func TestStatementsSendSessionRequestOptions(t *testing.T) {
	t.Parallel()
	const (
		update     = "UPDATE T SET v = 1 WHERE id = 1"
		truncation = "DELETE FROM `T` WHERE true"
	)
	for _, tc := range []struct {
		name, setup, sql, wire string
		partitioned            bool
		wantErr                string
	}{
		{name: "DML", sql: update, wire: update},
		{
			name: "EXPLAIN DML", sql: "EXPLAIN " + update, wire: update,
			// The fake server returns no plan, which is reported after the request.
			wantErr: "EXPLAIN statement is not supported for Cloud Spanner Emulator",
		},
		{name: "PARTITIONED DML", sql: "PARTITIONED " + update, wire: update, partitioned: true},
		{name: "autocommit PDML", setup: "SET AUTOCOMMIT_DML_MODE = 'PARTITIONED_NON_ATOMIC'", sql: update, wire: update, partitioned: true},
		{name: "TRUNCATE TABLE", sql: "TRUNCATE TABLE T", wire: truncation, partitioned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			h := newHeartbeatHarness(t)
			session := sessionForTM(t, h.tm)
			h.attachSessionClient(session)
			if tc.setup != "" {
				mustExec(t, ctx, session, tc.setup)
			}
			mustExec(t, ctx, session, "SET OPTIMIZER_VERSION = '7'")
			mustExec(t, ctx, session, "SET RPC_PRIORITY = 'LOW'")
			mustExec(t, ctx, session, "SET STATEMENT_TAG = 'tag1'")

			_, err := execSQL(t, ctx, session, tc.sql)
			if tc.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}

			obs, ok := lastSQLObservation(h.server.sqlObservations(), tc.wire)
			if !ok {
				t.Fatalf("no ExecuteSql for %q", tc.wire)
			}
			if obs.partitioned != tc.partitioned {
				t.Errorf("partitioned = %v, want %v", obs.partitioned, tc.partitioned)
			}
			if obs.optimizer != "7" || obs.priority != sppb.RequestOptions_PRIORITY_LOW || obs.reqTag != "tag1" {
				t.Errorf("sent optimizer=%q priority=%v tag=%q, want 7, PRIORITY_LOW, tag1", obs.optimizer, obs.priority, obs.reqTag)
			}
			if tag := session.systemVariables.Transaction.RequestTag; tag != "" {
				t.Errorf("STATEMENT_TAG = %q after the statement, want empty", tag)
			}
		})
	}
}
