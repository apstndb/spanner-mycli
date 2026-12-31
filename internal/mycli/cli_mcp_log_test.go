// Copyright 2027 apstndb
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
	"log/slog"
	"strings"
	"testing"

	"github.com/apstndb/spanner-mycli/enums"
	"google.golang.org/protobuf/types/known/structpb"
)

// Not parallel: it replaces the process-wide default logger.
func TestMCPDebugLogOmitsSecureContextValues(t *testing.T) {
	const secret = "s3cr3t"
	for _, tc := range []struct {
		name, sql string
		wantLog   string
	}{
		{name: "set", sql: "SET SECURE CONTEXT k = '" + secret + "'"},
		{name: "set with comments", sql: "/* c */ SET SECURE /* c */ CONTEXT k = '" + secret + "'; -- c"},
		{name: "malformed set", sql: "SET SECURE CONTEXT bad-key = '" + secret + "'"},
		{name: "show", sql: "SHOW SECURE CONTEXT"},
		{name: "other statements stay logged", sql: "SHOW VARIABLE CLI_VERSION", wantLog: "SHOW VARIABLE CLI_VERSION"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log lockedBuffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(old) })

			cli, session := newMCPHandlerTestCLI(t)
			// JSONL puts the value on the first output line, which is previewed.
			session.systemVariables.Display.CLIFormat = enums.DisplayModeJSONL
			session.secureContext = map[string]*structpb.Value{"k": structpb.NewStringValue(secret)}

			callMCPExecuteStatement(t, cli, tc.sql)

			got := log.String()
			if !strings.Contains(got, "MCP request received") {
				t.Fatalf("request was not logged: %s", got)
			}
			if strings.Contains(got, secret) {
				t.Errorf("log contains the Secure Context value: %s", got)
			}
			if !strings.Contains(got, tc.wantLog) {
				t.Errorf("log = %s, want %q", got, tc.wantLog)
			}
		})
	}
}
