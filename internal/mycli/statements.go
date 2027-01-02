// Copyright 2020 Google LLC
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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"github.com/apstndb/gsqlutils"
	"github.com/apstndb/memebridge"
	"github.com/apstndb/spancodec"
	"github.com/apstndb/spanner-mycli/enums"
	"github.com/apstndb/spanvalue"
	"github.com/apstndb/spanvalue/gcvctor"
	"github.com/cloudspannerecosystem/memefish/ast"
	"github.com/cloudspannerecosystem/memefish/token"
	"github.com/samber/lo"
	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
)

var transactionRe = regexp.MustCompile(`(?is)^(?:(READ\s+ONLY)|(READ\s+WRITE))$`)

// Order and sections should be matched in client_side_statement_def.go

// Native

type SelectStatement struct {
	Query string
}

func (s *SelectStatement) String() string {
	return s.Query
}

func (s *SelectStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	// Single lock acquisition for both DetermineTransaction and InTransaction check
	_, inTransaction, err := session.txn.DetermineTransactionAndState(ctx)
	if err != nil {
		return nil, err
	}

	qm := session.systemVariables.Query.QueryMode
	switch {
	case session.systemVariables.Query.TryPartitionQuery:
		return (&TryPartitionedQueryStatement{SQL: s.Query}).Execute(ctx, session, out)
	case qm != nil && *qm == sppb.ExecuteSqlRequest_PLAN:
		return executeExplain(ctx, session, s.Query, false, enums.ExplainFormatUnspecified, 0, nil)
	case qm != nil && *qm == sppb.ExecuteSqlRequest_PROFILE:
		return executeExplainAnalyze(ctx, session, s.Query, enums.ExplainFormatUnspecified, 0, nil)
	default:
		// NORMAL, WITH_STATS, and WITH_PLAN_AND_STATS use regular execution;
		// effectiveQueryMode() resolves the request-level mode and
		// finalizeQueryResult() adjusts stats/plan rendering.
		if !inTransaction && session.systemVariables.Query.AutoPartitionMode {
			return runPartitionedQuery(ctx, session, s.Query, out)
		}
		return executeSQL(ctx, session, s.Query, out)
	}
}

// ExportDataStatement runs a Spanner Graph algorithm query and persists its
// results according to the EXPORT DATA options. The persistence operation is
// non-transactional, so execution deliberately uses a single-use transaction
// instead of joining the session's current transaction.
//
// https://cloud.google.com/spanner/docs/graph/run-algorithms
type ExportDataStatement struct {
	SQL string
}

func (s *ExportDataStatement) String() string {
	return s.SQL
}

func (ExportDataStatement) isNonTransactionalMutationStatement() {}

func (s *ExportDataStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	if session.systemVariables.Query.TryPartitionQuery {
		return nil, errors.New("EXPORT DATA cannot be executed with CLI_TRY_PARTITION_QUERY=TRUE")
	}

	// Unlike SELECT and DML, EXPORT DATA cannot use the regular EXPLAIN path:
	// it must remain outside the session transaction. Fail closed instead of
	// letting effectiveQueryMode convert PLAN to PROFILE and execute the export.
	if lo.FromPtr(session.systemVariables.Query.QueryMode) == sppb.ExecuteSqlRequest_PLAN {
		return nil, errors.New("EXPORT DATA cannot be executed with CLI_QUERY_MODE=PLAN")
	}

	return executeSQLImplSingleUse(ctx, session, s.SQL, session.systemVariables, out)
}

type DmlStatement struct {
	Dml string
}

func (s *DmlStatement) String() string {
	return s.Dml
}

func (DmlStatement) isMutationStatement() {}

func (s *DmlStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	switch {
	case session.systemVariables.Query.TryPartitionQuery:
		return (&TryPartitionedQueryStatement{SQL: s.Dml}).Execute(ctx, session, out)
	case lo.FromPtr(session.systemVariables.Query.QueryMode) == sppb.ExecuteSqlRequest_PLAN:
		return executeExplain(ctx, session, s.Dml, true, enums.ExplainFormatUnspecified, 0, nil)
	case lo.FromPtr(session.systemVariables.Query.QueryMode) == sppb.ExecuteSqlRequest_PROFILE:
		return executeExplainAnalyzeDML(ctx, session, s.Dml, enums.ExplainFormatUnspecified, 0, nil)
	default:
		// NORMAL, WITH_STATS, and WITH_PLAN_AND_STATS use regular DML
		// execution; effectiveQueryMode() resolves the request-level mode.
		return bufferOrExecuteDML(ctx, session, s.Dml)
	}
}

type DdlStatement struct {
	Ddl string
}

func (s *DdlStatement) String() string {
	return s.Ddl
}

func (DdlStatement) isNonTransactionalMutationStatement() {}

func (s *DdlStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	return bufferOrExecuteDdlStatements(ctx, session, []string{s.Ddl})
}

// CreateDatabaseStatement is intentionally left on the MutationStatement path
// and outside CLI_DDL_IN_TRANSACTION_MODE (#402). UpdateDatabaseDdl admission
// applies to DdlStatement, BulkDdlStatement, and SYNC PROTO BUNDLE only.
type CreateDatabaseStatement struct {
	CreateStatement string
}

func (s *CreateDatabaseStatement) String() string {
	return s.CreateStatement
}

func (CreateDatabaseStatement) isMutationStatement() {}

func (s *CreateDatabaseStatement) isDetachedCompatible() {}

func (s *CreateDatabaseStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	op, err := session.adminClient.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          session.InstancePath(),
		CreateStatement: s.CreateStatement,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initiate database creation: %w", err)
	}

	dbResponse, err := op.Wait(ctx)
	if err != nil {
		return nil, fmt.Errorf("database creation operation failed: %w", err)
	}

	if dbResponse == nil || dbResponse.Name == "" {
		return nil, fmt.Errorf("database creation succeeded but response is missing database name")
	}

	// Return empty result like previous versions (non-breaking change)
	return &Result{}, nil
}

// Database

// UseStatement is actually implemented in cli.go because it needs to replace Session pointer in Cli.
type UseStatement struct {
	Database string
	Role     string
	NopStatement
}

func (s *UseStatement) isDetachedCompatible() {}

// DetachStatement is actually implemented in cli.go because it needs to replace Session pointer in Cli.
type DetachStatement struct {
	NopStatement
}

func (s *DetachStatement) isDetachedCompatible() {}

type DropDatabaseStatement struct {
	DatabaseId string
}

func (DropDatabaseStatement) isMutationStatement() {}

func (s *DropDatabaseStatement) isDetachedCompatible() {}

func (s *DropDatabaseStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	if err := session.adminClient.DropDatabase(ctx, &databasepb.DropDatabaseRequest{
		Database: databasePath(session.connection.Project, session.connection.Instance, s.DatabaseId),
	}); err != nil {
		return nil, err
	}

	return &Result{}, nil
}

type ShowDatabasesStatement struct{}

func (s *ShowDatabasesStatement) isDetachedCompatible() {}

var extractDatabaseRe = regexp.MustCompile(`projects/[^/]+/instances/[^/]+/databases/(.+)`)

// databaseNameRow is the row shape for SHOW DATABASES.
type databaseNameRow struct {
	Database string `spanner:"Database"`
}

var showDatabasesRowEncoder = spancodec.MustNewRowEncoder[databaseNameRow]()

func (s *ShowDatabasesStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	dbIter := session.adminClient.ListDatabases(ctx, &databasepb.ListDatabasesRequest{
		Parent: session.InstancePath(),
	})

	var items []databaseNameRow
	for database, err := range dbIter.All() {
		if err != nil {
			return nil, err
		}

		matched := extractDatabaseRe.FindStringSubmatch(database.GetName())
		if len(matched) < 2 {
			return nil, fmt.Errorf("unexpected database resource name format: %q", database.GetName())
		}
		items = append(items, databaseNameRow{Database: matched[1]})
	}

	return executeStructRows(showDatabasesRowEncoder, items, session, out)
}

// Split Points

// Schema related statements are defined in statements_schema.go

// Operations

type ShowSchemaUpdateOperations struct{}

func (s *ShowSchemaUpdateOperations) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	num := 0

	var rows []Row
	for op, err := range session.adminClient.ListOperations(ctx, &longrunningpb.ListOperationsRequest{
		Name: session.DatabasePath() + "/operations",
	}).All() {
		if err != nil {
			return nil, err
		}

		switch op.GetMetadata().GetTypeUrl() {
		case "type.googleapis.com/google.spanner.admin.database.v1.UpdateDatabaseDdlMetadata":
			// Only GetOperation contains progresses.
			if !op.GetDone() {
				op, err = session.adminClient.GetOperation(ctx, &longrunningpb.GetOperationRequest{
					Name: op.GetName(),
				})
				if err != nil {
					return nil, err
				}
			}

			var md databasepb.UpdateDatabaseDdlMetadata
			if err := op.GetMetadata().UnmarshalTo(&md); err != nil {
				return nil, err
			}

			for i := range md.GetStatements() {
				rows = append(rows, toRow(lo.Ternary(i == 0, lo.LastOrEmpty(strings.Split(op.GetName(), "/")), ""),
					md.GetStatements()[i]+";",
					lo.Ternary(i == 0, strconv.FormatBool(op.GetDone()), lo.Empty[string]()),
					lo.TernaryF(len(md.GetProgress()) > i, func() string {
						return fmt.Sprint(md.GetProgress()[i].GetProgressPercent())
					}, lo.Empty[string]),
					lo.TernaryF(len(md.GetCommitTimestamps()) > i, func() string {
						return md.GetCommitTimestamps()[i].AsTime().Format(time.RFC3339Nano)
					}, lo.Empty[string]),
					op.GetError().GetMessage()))
			}
			num++
		}
	}
	return &Result{
		TableHeader:  toTableHeader("OPERATION_ID", "STATEMENTS", "DONE", "PROGRESS", "COMMIT_TIMESTAMP", "ERROR"),
		Body:         PresentationBody(rows),
		AffectedRows: num,
	}, nil
}

type ShowOperationStatement struct {
	OperationId string
	Mode        string // "ASYNC" or "SYNC"
}

func (s *ShowOperationStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	// Check mode support
	if s.Mode == "SYNC" {
		return s.executeSyncMode(ctx, session)
	}

	operationName := s.OperationId

	// If the operation ID doesn't contain a full path, construct the full operation name
	if !strings.Contains(operationName, "/") {
		operationName = session.DatabasePath() + "/operations/" + operationName
	}

	return s.executeAsyncMode(ctx, session, operationName)
}

func (s *ShowOperationStatement) executeSyncMode(ctx context.Context, session *Session) (*Result, error) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	return s.executeSyncModeWithTicks(ctx, session, ticker.C)
}

// executeSyncModeWithTicks is the SYNC wait loop with an injected tick source so
// unit tests can exercise poll exits without waiting five seconds.
func (s *ShowOperationStatement) executeSyncModeWithTicks(ctx context.Context, session *Session, ticks <-chan time.Time) (*Result, error) {
	operationName := s.OperationId

	// If the operation ID doesn't contain a full path, construct the full operation name
	if !strings.Contains(operationName, "/") {
		operationName = session.DatabasePath() + "/operations/" + operationName
	}

	// Get the specific operation
	op, err := session.adminClient.GetOperation(ctx, &longrunningpb.GetOperationRequest{
		Name: operationName,
	})
	if err != nil {
		// The operation proto is not identified yet, so schema generation is not
		// bumped. Cancellation still gets a SHOW OPERATION hint because the ID is
		// already known from the statement.
		return nil, handleShowOperationSyncWaitError(session, nil, operationName, fmt.Errorf("failed to get operation %q: %w", operationName, err))
	}

	// If operation is already done, format the fetched proto. Do not refetch:
	// a redundant GetOperation can lose the completed result on cancel/deadline.
	if op.GetDone() {
		return formatShowOperation(op)
	}

	// Start progress monitoring
	var p *mpb.Progress
	var bar *mpb.Bar
	teardown := func() {
		if bar != nil {
			bar.Abort(true)
		}
		if p != nil {
			p.Wait()
		}
	}

	// Extract operation description for progress bar
	operationDesc := s.getOperationDescription(op)

	if session.systemVariables.Display.EnableProgressBar {
		p = newProgressWithTTY(ctx, session)
		if p != nil {
			bar = p.AddBar(int64(100),
				mpb.PrependDecorators(
					decor.Spinner(nil, decor.WCSyncSpaceR),
					decor.Name(progressLabel(operationDesc), decor.WCSyncSpaceR),
					decor.Percentage(decor.WCSyncSpace),
					decor.Elapsed(decor.ET_STYLE_MMSS, decor.WCSyncSpace)),
				mpb.BarRemoveOnComplete(),
			)
			bar.EnableTriggerComplete()
			defer teardown()
		}
	}

	// Update progress bar with initial status
	if bar != nil && !bar.Completed() {
		progressPercent := s.getOperationProgress(op)
		bar.SetCurrent(int64(progressPercent))
	}

	// Polling loop
	for !op.GetDone() {
		select {
		case <-ticks:
			// Continue polling
		case <-ctx.Done():
			return nil, handleShowOperationSyncWaitError(session, op, operationName, ctx.Err())
		}

		// Poll the operation. Keep the last identified proto on error so a failed
		// UpdateDatabaseDdl poll can still invalidate the schema cache.
		polledOp, err := session.adminClient.GetOperation(ctx, &longrunningpb.GetOperationRequest{
			Name: operationName,
		})
		if err != nil {
			return nil, handleShowOperationSyncWaitError(session, op, operationName, fmt.Errorf("failed to poll operation %q: %w", operationName, err))
		}
		op = polledOp

		// Update progress bar
		if bar != nil && !bar.Completed() {
			progressPercent := s.getOperationProgress(op)
			bar.SetCurrent(int64(progressPercent))
		}
	}

	// Operation completed, update progress bar to 100%
	if bar != nil && !bar.Completed() {
		bar.SetCurrent(100)
	}

	// Return final operation status from the last poll. Do not refetch.
	return formatShowOperation(op)
}

const updateDatabaseDdlMetadataTypeURL = "type.googleapis.com/google.spanner.admin.database.v1.UpdateDatabaseDdlMetadata"

func isUpdateDatabaseDdlOperation(op *longrunningpb.Operation) bool {
	return op.GetMetadata().GetTypeUrl() == updateDatabaseDdlMetadataTypeURL
}

// handleShowOperationSyncWaitError applies SHOW OPERATION SYNC's wait-exit policy.
//
// Schema-cache invalidation is conditional, unlike handleDdlWaitError: this path
// monitors arbitrary long-running operations, so IncrementSchemaGeneration runs
// only after an UpdateDatabaseDdl operation has been identified. Cancellation
// still wraps a SHOW OPERATION hint because the operation ID is known from the
// statement even when GetOperation never succeeded. The cause is wrapped with %w
// so errors.Is(err, context.Canceled) continues to work for callers.
func handleShowOperationSyncWaitError(session *Session, op *longrunningpb.Operation, operationName string, err error) error {
	if isUpdateDatabaseDdlOperation(op) {
		session.IncrementSchemaGeneration()
	}
	if !isCancellationError(err) {
		return err
	}
	return showOperationSyncCancellationError(operationName, err)
}

func showOperationSyncCancellationError(operationName string, cause error) error {
	operationID := lo.LastOrEmpty(strings.Split(operationName, "/"))
	return fmt.Errorf("stopped waiting for operation; it may still be running server-side, check it with: SHOW OPERATION '%s': %w", operationID, cause)
}

func (s *ShowOperationStatement) executeAsyncMode(ctx context.Context, session *Session, operationName string) (*Result, error) {
	// Get the specific operation
	op, err := session.adminClient.GetOperation(ctx, &longrunningpb.GetOperationRequest{
		Name: operationName,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get operation %q: %w", operationName, err)
	}
	return formatShowOperation(op)
}

// formatShowOperation renders a fetched long-running operation as a SHOW OPERATION result.
func formatShowOperation(op *longrunningpb.Operation) (*Result, error) {
	var rows []Row

	// Handle different operation types
	metadata := op.GetMetadata()
	if metadata == nil {
		// Handle operations with no metadata
		operationId := lo.LastOrEmpty(strings.Split(op.GetName(), "/"))
		rows = append(rows, toRow(
			operationId,
			"N/A (No metadata available)",
			strconv.FormatBool(op.GetDone()),
			"N/A",
			"N/A",
			op.GetError().GetMessage(),
		))
	} else {
		switch metadata.GetTypeUrl() {
		case updateDatabaseDdlMetadataTypeURL:
			var md databasepb.UpdateDatabaseDdlMetadata
			if err := metadata.UnmarshalTo(&md); err != nil {
				return nil, fmt.Errorf("failed to unmarshal UpdateDatabaseDdlMetadata: %w", err)
			}

			operationId := lo.LastOrEmpty(strings.Split(op.GetName(), "/"))
			errorMessage := ""
			if opError := op.GetError(); opError != nil {
				errorMessage = opError.GetMessage()
			}
			rows = append(rows, formatUpdateDatabaseDdlRows(operationId, &md, op.GetDone(), errorMessage)...)

		default:
			// For other operation types, show basic information
			operationId := lo.LastOrEmpty(strings.Split(op.GetName(), "/"))
			rows = append(rows, toRow(
				operationId,
				"N/A (Non-DDL Operation)",
				strconv.FormatBool(op.GetDone()),
				"N/A",
				"N/A",
				op.GetError().GetMessage(),
			))
		}
	}

	if len(rows) == 0 {
		return nil, fmt.Errorf("operation %q not found or has no statements", op.GetName())
	}

	return &Result{
		TableHeader:  toTableHeader("OPERATION_ID", "STATEMENTS", "DONE", "PROGRESS", "COMMIT_TIMESTAMP", "ERROR"),
		Body:         PresentationBody(rows),
		AffectedRows: 1, // We're showing one operation
	}, nil
}

func (s *ShowOperationStatement) getOperationDescription(op *longrunningpb.Operation) string {
	metadata := op.GetMetadata()
	if metadata == nil {
		operationId := lo.LastOrEmpty(strings.Split(op.GetName(), "/"))
		return fmt.Sprintf("Operation %s", operationId)
	}

	switch metadata.GetTypeUrl() {
	case updateDatabaseDdlMetadataTypeURL:
		var md databasepb.UpdateDatabaseDdlMetadata
		if err := metadata.UnmarshalTo(&md); err != nil {
			operationId := lo.LastOrEmpty(strings.Split(op.GetName(), "/"))
			return fmt.Sprintf("Operation %s", operationId)
		}

		if len(md.GetStatements()) > 0 {
			return md.GetStatements()[0] // Use first statement as description
		}

		operationId := lo.LastOrEmpty(strings.Split(op.GetName(), "/"))
		return fmt.Sprintf("DDL Operation %s", operationId)

	default:
		operationId := lo.LastOrEmpty(strings.Split(op.GetName(), "/"))
		return fmt.Sprintf("Operation %s", operationId)
	}
}

func (s *ShowOperationStatement) getOperationProgress(op *longrunningpb.Operation) float64 {
	metadata := op.GetMetadata()
	if metadata == nil {
		return 0.0
	}

	switch metadata.GetTypeUrl() {
	case updateDatabaseDdlMetadataTypeURL:
		var md databasepb.UpdateDatabaseDdlMetadata
		if err := metadata.UnmarshalTo(&md); err != nil {
			return 0.0
		}

		if len(md.GetProgress()) > 0 {
			// Return average progress if multiple statements
			var total float64
			for _, p := range md.GetProgress() {
				total += float64(p.GetProgressPercent())
			}
			return total / float64(len(md.GetProgress()))
		}

		return 0.0

	default:
		return 0.0
	}
}

// Protocol Buffers related statements are defined in statements_proto.go

// TRUNCATE TABLE

type TruncateTableStatement struct {
	Schema string
	Table  string
}

func (TruncateTableStatement) isMutationStatement() {}

func (s *TruncateTableStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	if session.txn.InReadWriteTransaction() {
		// PartitionedUpdate creates a new transaction and it could cause dead lock with the current running transaction.
		return nil, errors.New(`"TRUNCATE TABLE" can not be used in a read-write transaction`)
	}
	if session.txn.InReadOnlyTransaction() {
		// Just for user-friendly.
		return nil, errors.New(`"TRUNCATE TABLE" can not be used in a read-only transaction`)
	}

	dialect := session.systemVariables.Feature.DatabaseDialect
	target := spanvalue.QuoteIdentifier(dialect, s.Table)
	if s.Schema != "" {
		target = spanvalue.QuoteIdentifier(dialect, s.Schema) + "." + target
	}

	return executePDML(ctx, session, fmt.Sprintf("DELETE FROM %s WHERE true", target))
}

// EXPLAIN, EXPLAIN ANALYZE and DESCRIBE related statements are defined in statements_explain.go

// Partitioned DML

type PartitionedDmlStatement struct {
	Dml string
}

func (PartitionedDmlStatement) isMutationStatement() {}

func (s *PartitionedDmlStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	if session.txn.InReadWriteTransaction() {
		// PartitionedUpdate creates a new transaction and it could cause dead lock with the current running transaction.
		return nil, errors.New(`partitioned DML statement can not be run in a read-write transaction`)
	}
	if session.txn.InReadOnlyTransaction() {
		// Just for user-friendly.
		return nil, errors.New(`partitioned DML statement can not be run in a read-only transaction`)
	}

	return executePDML(ctx, session, s.Dml)
}

// Partitioned Query related statements are defined in statements_partitioned_query.go

// Transaction related statements are defined in statements_transaction.go

// Batching

type batchMode int

const (
	batchModeDDL batchMode = iota + 1
	batchModeDML
)

type BulkDdlStatement struct {
	Ddls []string
}

func (s *BulkDdlStatement) String() string {
	return strings.Join(s.Ddls, ";\n")
}

func (BulkDdlStatement) isNonTransactionalMutationStatement() {}

func (s *BulkDdlStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	return executeDdlStatements(ctx, session, s.Ddls)
}

// preparedDDLStatement is a nonempty RUN BATCH payload after local descriptor
// validation and transaction admission. Execute must not rematerialize
// descriptors or call prepareDDLInTransaction again.
type preparedDDLStatement struct {
	ddls        []string
	descriptors []byte
	prep        *ddlTxnPrep
}

func (s *preparedDDLStatement) String() string {
	return strings.Join(s.ddls, ";\n")
}

func (preparedDDLStatement) isNonTransactionalMutationStatement() {}

func (s *preparedDDLStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	return executePreparedDdlStatements(ctx, session, s.ddls, s.prep, s.descriptors)
}

type BatchDMLStatement struct {
	DMLs []spanner.Statement
}

func (BatchDMLStatement) isMutationStatement() {}

func (s *BatchDMLStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	return executeBatchDML(ctx, session, s.DMLs)
}

type StartBatchStatement struct {
	Mode batchMode
}

func (s *StartBatchStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	result := &Result{KeepVariables: true}
	if s.Mode == batchModeDDL {
		if session.batch.IsActive() {
			return nil, fmt.Errorf("already in batch, you should execute ABORT BATCH")
		}
		prep, err := prepareDDLInTransaction(ctx, session)
		if err != nil {
			return nil, err
		}
		if prep != nil && prep.committed {
			// CLI_DDL_IN_TRANSACTION_MODE committed the open transaction, so
			// report that commit the same way as COMMIT.
			result = &Result{CommitTimestamp: prep.commitTS, CommitStats: prep.resp.CommitStats}
		}
	} else if session.txn != nil && session.txn.HasAutomaticDML() {
		return nil, fmt.Errorf("already in batch, you should execute ABORT BATCH")
	}
	if err := session.batch.Start(s.Mode); err != nil {
		return nil, err
	}
	return result, nil
}

type AbortBatchStatement struct{}

func (s *AbortBatchStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	session.batch.Abort()
	if session.txn != nil {
		session.txn.DiscardAutomaticDML()
	}
	return &Result{KeepVariables: true}, nil
}

type RunBatchStatement struct{}

func (s *RunBatchStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	return runBatch(ctx, session, out)
}

func runBatch(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	if err := session.failStatementIfReadOnly(); err != nil {
		return nil, err
	}
	if session.batch.IsActive() {
		if bulk, ok := session.batch.Current().(*BulkDdlStatement); ok && len(bulk.Ddls) > 0 {
			descriptors, err := marshalDDLProtoDescriptors(session)
			if err != nil {
				return nil, err
			}
			prep, err := prepareDDLInTransaction(ctx, session)
			if err != nil {
				return nil, err
			}
			batch, err := session.batch.TakeForExecution()
			if err != nil {
				return nil, annotateDDLAfterCommit(prep, err)
			}
			taken, ok := batch.(*BulkDdlStatement)
			if !ok {
				return nil, annotateDDLAfterCommit(prep, fmt.Errorf("internal error: expected *BulkDdlStatement"))
			}
			return session.ExecuteStatementWithOutput(ctx, &preparedDDLStatement{
				ddls:        taken.Ddls,
				descriptors: descriptors,
				prep:        prep,
			}, out)
		}
		batch, err := session.batch.TakeForExecution()
		if err != nil {
			return nil, err
		}

		result, err := session.ExecuteStatementWithOutput(ctx, batch, out)
		if err != nil {
			return nil, err
		}
		return result, nil
	}

	if session.txn == nil || !session.txn.HasAutomaticDML() {
		return nil, errors.New("no active batch")
	}
	result, err := session.txn.FlushAutomaticDML(ctx)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, errors.New("no active batch")
	}
	return result, nil
}

// System Variable related statements are defined in statements_system_variable.go

// Query Parameter related statements are defined in statements_params.go

// Mutation related statements are defined in statements_mutations.go

// Query Profiles related statements are defined in statements_query_profile

// LLM related statements are defined in statements_llm.go

// BigQuery related statements live in internal/mycli/feature/bigquery (#778).

// CQL statements live in internal/mycli/feature/cql (#778).

// CLI control

type HelpStatement struct{}

func (s *HelpStatement) isDetachedCompatible() {}

func (s *HelpStatement) allowedDuringSavepointRecovery() {}

// helpRow is the row shape for HELP.
type helpRow struct {
	Usage  string `spanner:"Usage"`
	Syntax string `spanner:"Syntax"`
}

var helpRowEncoder = spancodec.MustNewRowEncoder[helpRow]()

func (s *HelpStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	var items []helpRow
	for _, stmt := range activeStatementDefs {
		for _, desc := range stmt.Descriptions {
			items = append(items, helpRow{Usage: desc.Usage, Syntax: desc.Syntax + ";"})
		}
	}

	// session is nil when HELP is rendered without a connection.
	result, err := executeStructRows(helpRowEncoder, items, session, out)
	if err != nil {
		return nil, err
	}
	result.KeepVariables = true
	return result, nil
}

type ExitStatement struct {
	NopStatement
}

func (s *ExitStatement) isDetachedCompatible() {}

type NopStatement struct{}

func (s *NopStatement) Execute(ctx context.Context, session *Session, out OperationOutput) (*Result, error) {
	// do nothing
	return &Result{}, nil
}

// end of statements

// Helper function for statements.go.

func newStatement(sql string, params map[string]ast.Node, includeType bool) (spanner.Statement, error) {
	usedParamNames, err := usedQueryParameterNames(sql)
	if err != nil {
		return spanner.Statement{}, err
	}

	filteredParams := make(map[string]ast.Node)
	for _, name := range usedParamNames {
		node, ok, err := lookupParam(params, name)
		if err != nil {
			return spanner.Statement{}, err
		}
		if ok {
			// Bind under the first SQL spelling of this logical name. The SQL
			// bytes are not rewritten. Spanner matches later case variants of
			// the same name without a second RPC key.
			filteredParams[name] = node
		}
	}

	genParams, err := generateParams(filteredParams, includeType)
	if err != nil {
		return spanner.Statement{}, err
	}
	return spanner.Statement{
		SQL:    sql,
		Params: genParams,
	}, nil
}

func usedQueryParameterNames(s string) ([]string, error) {
	var names []string
	for tok, err := range gsqlutils.NewLexerSeq("", s) {
		if err != nil {
			return nil, err
		}
		if tok.Kind != token.TokenParam {
			continue
		}
		name := tok.AsString
		if slices.ContainsFunc(names, func(existing string) bool {
			return strings.EqualFold(existing, name)
		}) {
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

// formatUpdateDatabaseDdlRows formats UpdateDatabaseDdlMetadata into rows for SHOW OPERATION format
func formatUpdateDatabaseDdlRows(operationId string, md *databasepb.UpdateDatabaseDdlMetadata, done bool, errorMessage string) []Row {
	var rows []Row
	for i := range md.GetStatements() {
		rows = append(rows, toRow(
			lo.Ternary(i == 0, operationId, ""),
			md.GetStatements()[i]+";",
			lo.Ternary(i == 0, strconv.FormatBool(done), lo.Empty[string]()),
			lo.TernaryF(len(md.GetProgress()) > i, func() string {
				return fmt.Sprint(md.GetProgress()[i].GetProgressPercent())
			}, lo.Empty[string]),
			lo.TernaryF(len(md.GetCommitTimestamps()) > i, func() string {
				return md.GetCommitTimestamps()[i].AsTime().Format(time.RFC3339Nano)
			}, lo.Empty[string]),
			errorMessage,
		))
	}
	return rows
}

func generateParams(paramsNodeMap map[string]ast.Node, includeType bool) (map[string]any, error) {
	result := make(map[string]any)
	for k, v := range paramsNodeMap {
		switch v := v.(type) {
		case *boundParameter:
			result[k] = cloneParameterValue(v.value)
		case ast.Type:
			if !includeType {
				continue
			}

			typ, err := memebridge.MemefishTypeToSpannerpbType(v)
			if err != nil {
				return nil, err
			}
			result[k] = gcvctor.NullOf(typ)
		case ast.Expr:
			expr, err := memebridge.MemefishExprToGCV(v)
			if err != nil {
				return nil, err
			}
			result[k] = expr
		}
	}
	return result, nil
}
