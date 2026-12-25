// Copyright 2026 apstndb
// SPDX-License-Identifier: Apache-2.0

package mycli

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"github.com/apstndb/spanner-mycli/enums"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// float64EchoServer records the parameters it received. Its row holds the
// received value unchanged and a reciprocal computed here with Go arithmetic.
// The reciprocal is simulated, so it says nothing about a Spanner engine.
type float64EchoServer struct {
	partitionFanInServer
	mu       sync.Mutex
	requests []*sppb.ExecuteSqlRequest
}

func (s *float64EchoServer) received() []*sppb.ExecuteSqlRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *float64EchoServer) ExecuteStreamingSql(r *sppb.ExecuteSqlRequest, stream sppb.Spanner_ExecuteStreamingSqlServer) error {
	s.mu.Lock()
	s.requests = append(s.requests, proto.CloneOf(r))
	s.mu.Unlock()
	received := r.Params.GetFields()["p"]
	reciprocal := structpb.NewNumberValue(1 / received.GetNumberValue())
	if f := reciprocal.GetNumberValue(); math.IsInf(f, 0) {
		// Spanner encodes non-finite FLOAT64 values as strings.
		reciprocal = structpb.NewStringValue(map[bool]string{false: "Infinity", true: "-Infinity"}[f < 0])
	}
	float64Type := &sppb.Type{Code: sppb.TypeCode_FLOAT64}
	return stream.Send(&sppb.PartialResultSet{
		Metadata: &sppb.ResultSetMetadata{
			RowType: &sppb.StructType{Fields: []*sppb.StructType_Field{
				{Name: "v", Type: float64Type}, {Name: "reciprocal", Type: float64Type},
			}},
			Transaction: &sppb.Transaction{ReadTimestamp: timestamppb.New(time.Unix(1700000000, 0))},
		},
		Values: []*structpb.Value{received, reciprocal},
		Last:   true,
	})
}

// SHOW PARAM and JSONL already print FLOAT64 values that parse back to the
// same bits, so signed zeros need no separate diagnostic mode.
func TestFloat64ParamBitsOnWire(t *testing.T) {
	negativeZero := math.Copysign(0, -1)
	for _, tc := range []struct {
		sql, show, jsonl string
		want             float64
	}{
		{"0.0", "0", `{"v":0,"reciprocal":"Infinity"}`, 0},
		{"+0.0", "0", `{"v":0,"reciprocal":"Infinity"}`, 0},
		{"-0.0", "-0", `{"v":-0,"reciprocal":"-Infinity"}`, negativeZero},
		{"CAST('-0' AS FLOAT64)", "-0", `{"v":-0,"reciprocal":"-Infinity"}`, negativeZero},
		// TABLE shows six decimals for this value.
		{"0.30000000000000004", "0.30000000000000004", `{"v":0.30000000000000004,"reciprocal":3.333333333333333}`, 0.30000000000000004},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			server := &float64EchoServer{}
			session, vars := newBufconnQuerySession(t, server)
			vars.Display.CLIFormat = enums.DisplayModeJSONL
			cli := &Cli{SessionHandler: NewSessionHandler(session), SystemVariables: vars}
			run := func(sql string) string {
				t.Helper()
				stmt, err := BuildStatement(sql)
				if err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				if _, err := cli.executeStatement(t.Context(), stmt, false, sql, &out); err != nil {
					t.Fatal(err)
				}
				return out.String()
			}

			run("SET PARAM p = " + tc.sql)
			if got := run("SHOW PARAM p"); !strings.Contains(got, `{"name":"Value","value":"`+tc.show+`"}`) {
				t.Errorf("SHOW PARAM: %s", got)
			}
			if n := len(server.received()); n != 0 {
				t.Fatalf("SET PARAM and SHOW PARAM sent %d queries", n)
			}

			got := run("SELECT @p AS v, IEEE_DIVIDE(1, @p) AS reciprocal")

			// The value that crossed the gRPC connection.
			requests := server.received()
			if len(requests) != 1 {
				t.Fatalf("server received %d queries, want 1", len(requests))
			}
			sent, isNumber := requests[0].GetParams().GetFields()["p"].GetKind().(*structpb.Value_NumberValue)
			if !isNumber || math.Float64bits(sent.NumberValue) != math.Float64bits(tc.want) {
				t.Errorf("sent %v, want bits %016x", sent, math.Float64bits(tc.want))
			}
			if code := requests[0].GetParamTypes()["p"].GetCode(); code != sppb.TypeCode_FLOAT64 {
				t.Errorf("sent type %v", code)
			}

			// The value printed after the response, and the simulated reciprocal.
			var printed []string
			for line := range strings.Lines(got) {
				if strings.HasPrefix(line, "{") {
					printed = append(printed, strings.TrimSuffix(line, "\n"))
				}
			}
			if len(printed) != 1 || printed[0] != tc.jsonl {
				t.Fatalf("JSONL: %q, want %s", got, tc.jsonl)
			}
			var row struct{ V float64 }
			if err := json.Unmarshal([]byte(printed[0]), &row); err != nil || math.Float64bits(row.V) != math.Float64bits(tc.want) {
				t.Errorf("JSONL parses back to %016x, %v", math.Float64bits(row.V), err)
			}
		})
	}
}

// An integer literal has no negative zero, so the sign is lost before binding.
func TestIntegerParamHasNoNegativeZero(t *testing.T) {
	expr, err := parseMemefishExpr("", "-0")
	if err != nil {
		t.Fatal(err)
	}
	typ, value, err := parameterDescription(expr)
	if err != nil || typ != "INT64" || value.Value.GetStringValue() != "0" {
		t.Fatalf("got %s %v, %v", typ, value, err)
	}
}
