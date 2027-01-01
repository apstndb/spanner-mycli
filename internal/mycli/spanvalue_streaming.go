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
	"errors"
	"fmt"
	"io"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"github.com/apstndb/spanner-mycli/enums"
	"github.com/apstndb/spanner-mycli/internal/mycli/format"
	"github.com/apstndb/spanvalue"
	"github.com/apstndb/spanvalue/writer"
)

// executeStreamingSQLWithSpanvalueWriter is a PoC path that lets spanvalue drive
// RowIterator streaming directly for formats whose writer package can consume
// *spanner.Row values without the intermediate Row/Cell layer.
func executeStreamingSQLWithSpanvalueWriter(qe *queryExecution) (*Result, bool, error) {
	w, handled, err := newSpanvalueRowIteratorWriter(qe)
	if err != nil || !handled {
		if err != nil && qe.Iter != nil {
			// Writer setup failed before RunRowIterator could take ownership.
			qe.Iter.Stop()
		}
		return nil, handled, err
	}

	rowIterResult, rowCount, err := runSpanvalueRowIterator(qe, w)
	if err != nil {
		return nil, true, normalizeSpanvalueWriterError(err)
	}

	fields, queryStats, queryPlan := rowIteratorResultParts(rowIterResult)
	result := &Result{
		TableHeader:      toTableHeader(fields),
		AffectedRows:     int(rowCount),
		Body:             DeliveredBody(),
		SQLExportAllowed: qe.Render.ValueFmtMode == format.SQLLiteralValues,
	}

	if err := qe.finalizeQueryResult(result, queryStats, queryPlan); err != nil {
		return nil, true, err
	}
	return result, true, nil
}

// executeStreamingSQLWithSpanvalueProcessor uses spanvalue's RowIterator hooks
// for formats that still need spanner-mycli's RowProcessor/StreamingFormatter
// stack, such as TABLE, TAB, TSV, VERTICAL, HTML, and XML.
func executeStreamingSQLWithSpanvalueProcessor(qe *queryExecution) (*Result, error) {
	if qe.Processor == nil {
		// Spanvalue-writer formats stream without a processor and must have
		// been handled by executeStreamingSQLWithSpanvalueWriter.
		qe.Iter.Stop()
		return nil, fmt.Errorf("no streaming processor for format %v", qe.Render.CLIFormat)
	}

	rowTransform := spannerRowToRow(qe.Render.Spanvalue, qe.Render.TypeStyles, qe.Render.NullStyle)
	if qe.Render.ValueFmtMode == format.JSONValues {
		rowTransform = withRawJSONMarker(rowTransform)
	}

	rowIterResult, rowCount, err := runSpanvalueRowIteratorWithProcessor(qe, rowTransform)
	if err != nil {
		return nil, err
	}

	fields, queryStats, queryPlan := rowIteratorResultParts(rowIterResult)
	result := &Result{
		TableHeader:      toTableHeader(fields),
		AffectedRows:     int(rowCount),
		Body:             DeliveredBody(),
		SQLExportAllowed: qe.Render.ValueFmtMode == format.SQLLiteralValues,
	}

	if err := qe.finalizeQueryResult(result, queryStats, queryPlan); err != nil {
		return nil, err
	}
	return result, nil
}

func newSpanvalueRowIteratorWriter(qe *queryExecution) (writer.RowIteratorWriter, bool, error) {
	return newSpanvalueRowIteratorWriterFor(qe.outputWriter(), qe.Render.Export, qe.Render.Spanvalue)
}

// exportWriterOptions is the subset of live settings consumed by the shared
// CSV/JSONL/SQL spanvalue writers. Callers pass io.Writer and FormatConfig
// separately so this value never carries Registry, callbacks, LastResult,
// StreamManager, or mutable settings maps.
type exportWriterOptions struct {
	CLIFormat       enums.DisplayMode
	SkipColumnNames bool
	SQLTableName    string
	SQLBatchSize    int64
	DatabaseDialect databasepb.DatabaseDialect
}

func exportWriterOptionsFrom(sysVars *systemVariables) exportWriterOptions {
	if sysVars == nil {
		return exportWriterOptions{}
	}
	return exportWriterOptions{
		CLIFormat:       sysVars.Display.CLIFormat,
		SkipColumnNames: sysVars.Display.SkipColumnNames,
		SQLTableName:    sysVars.Display.SQLTableName,
		SQLBatchSize:    sysVars.Display.SQLBatchSize,
		DatabaseDialect: sysVars.Feature.DatabaseDialect,
	}
}

// usesSpanvalueWriter reports whether mode is emitted by a spanvalue writer
// (newSpanvalueRowIteratorWriterFor). These formats have exactly one
// byte-emitting implementation: streaming query results, partitioned query
// fan-in, client-side virtual result sets, typed buffered results
// (writeTypedRows), and display-text presentation replay (writeDisplayRows) all
// go through the same writers.
func usesSpanvalueWriter(mode enums.DisplayMode) bool {
	switch mode {
	case enums.DisplayModeCSV, enums.DisplayModeJSONL,
		enums.DisplayModeSQLInsert, enums.DisplayModeSQLInsertOrIgnore, enums.DisplayModeSQLInsertOrUpdate:
		return true
	default:
		return false
	}
}

// newSpanvalueRowIteratorWriterFor builds the spanvalue RowIteratorWriter for
// the current CLI_FORMAT writing to out, shared by the query streaming path
// and the client-side virtual result set path (streamStructRows). A nil out
// requests the buffered fallback.
func newSpanvalueRowIteratorWriterFor(out io.Writer, opts exportWriterOptions, fc *spanvalue.FormatConfig) (writer.RowIteratorWriter, bool, error) {
	if out == nil {
		return nil, false, nil
	}

	switch opts.CLIFormat {
	case enums.DisplayModeCSV:
		w, err := writer.NewCSVWriter(
			out,
			writer.WithFormatter(fc),
			writer.WithHeader(!opts.SkipColumnNames),
			writer.WithUnnamedFieldNamer(nil),
			writer.WithFlushEachRow(),
		)
		if err != nil {
			return nil, true, err
		}
		return w, true, nil
	case enums.DisplayModeJSONL:
		w, err := writer.NewJSONLWriter(
			out,
			writer.WithFormatter(fc),
			writer.WithUnnamedFieldNamer(nil),
		)
		if err != nil {
			return nil, true, err
		}
		return w, true, nil
	case enums.DisplayModeSQLInsert, enums.DisplayModeSQLInsertOrIgnore, enums.DisplayModeSQLInsertOrUpdate:
		if opts.SQLTableName == "" {
			return nil, true, fmt.Errorf("SQL export requires a table name. Auto-detection failed (query may be too complex).\n" +
				"Options:\n" +
				"  1. Use DUMP TABLES for full table exports\n" +
				"  2. Set CLI_SQL_TABLE_NAME explicitly for complex queries\n" +
				"  3. Ensure your query matches: SELECT * FROM table_name [WHERE/ORDER BY/LIMIT]")
		}
		batchSize, err := spanvalueSQLBatchSize(opts.SQLBatchSize)
		if err != nil {
			return nil, true, err
		}
		w, err := writer.NewSQLInsertWriter(
			out,
			opts.SQLTableName,
			writer.WithFormatter(fc),
			writer.WithSQLBatchSize(batchSize),
			writer.WithSQLDialect(opts.DatabaseDialect),
			writer.WithSQLInsertKind(spanvalueSQLInsertKind(opts.CLIFormat)),
		)
		if err != nil {
			return nil, true, err
		}
		return w, true, nil
	default:
		return nil, false, nil
	}
}

func spanvalueSQLInsertKind(mode enums.DisplayMode) writer.SQLInsertKind {
	switch mode {
	case enums.DisplayModeSQLInsertOrIgnore:
		return writer.SQLInsertOrIgnore
	case enums.DisplayModeSQLInsertOrUpdate:
		return writer.SQLInsertOrUpdate
	default:
		return writer.SQLInsert
	}
}

func spanvalueSQLBatchSize(batchSize int64) (int, error) {
	if batchSize < 0 {
		return 0, fmt.Errorf("CLI_SQL_BATCH_SIZE cannot be negative: %d", batchSize)
	}

	const maxBatchSize = 10000
	if batchSize > maxBatchSize {
		return 0, fmt.Errorf("CLI_SQL_BATCH_SIZE %d exceeds maximum supported value of %d (limited for Spanner mutation constraints)", batchSize, maxBatchSize)
	}

	maxInt := int64(int(^uint(0) >> 1))
	if batchSize > maxInt {
		return 0, fmt.Errorf("CLI_SQL_BATCH_SIZE %d exceeds maximum supported value on this platform", batchSize)
	}
	return int(batchSize), nil
}

func runSpanvalueRowIterator(qe *queryExecution, w writer.RowIteratorWriter) (*writer.RowIteratorResult, int64, error) {
	hooks := writer.RowIteratorHooksFromWriter(w)

	return runRowIteratorTransform(
		qe.Iter,
		func(row *spanner.Row) (*spanner.Row, error) { return row, nil },
		rowIteratorSink[*spanner.Row]{
			PrepareMetadata: func(md *sppb.ResultSetMetadata) error {
				if hooks.PrepareMetadata != nil {
					if err := hooks.PrepareMetadata(md); err != nil {
						return err
					}
				}
				qe.noteStreamed()
				return nil
			},
			Write: func(row *spanner.Row) error {
				if hooks.WriteRow != nil {
					if err := hooks.WriteRow(row); err != nil {
						return err
					}
				}
				qe.noteStreamed()
				return nil
			},
			Finish: func(result *writer.RowIteratorResult, _ int64) error {
				if hooks.Finish == nil {
					return nil
				}
				return hooks.Finish(result)
			},
		},
		withRowIteratorMetrics(qe.Metrics),
		withRowIteratorReceipt(qe.Receipt),
	)
}

func runSpanvalueRowIteratorWithProcessor(
	qe *queryExecution,
	rowTransform func(*spanner.Row) (Row, error),
) (*writer.RowIteratorResult, int64, error) {
	initialized := false

	initProcessor := func(md *sppb.ResultSetMetadata) error {
		if initialized || md == nil {
			return nil
		}
		if err := qe.Processor.Init(md, qe.Render.Formatter); err != nil {
			return fmt.Errorf("failed to initialize processor: %w", err)
		}
		initialized = true
		return nil
	}

	return runRowIteratorTransform(
		qe.Iter,
		rowTransform,
		rowIteratorSink[Row]{
			PrepareMetadata: func(md *sppb.ResultSetMetadata) error {
				if err := initProcessor(md); err != nil {
					return err
				}
				if md != nil {
					qe.noteStreamed()
				}
				return nil
			},
			Write: func(row Row) error {
				if err := qe.Processor.ProcessRow(row); err != nil {
					return err
				}
				qe.noteStreamed()
				return nil
			},
			Finish: func(result *writer.RowIteratorResult, rowCount int64) error {
				_, queryStats, _ := rowIteratorResultParts(result)
				var metadata *sppb.ResultSetMetadata
				if result != nil {
					metadata = result.Metadata
				}
				if err := initProcessor(metadata); err != nil {
					return err
				}
				parsedStats, _ := parseQueryStats(queryStats)
				if err := qe.Processor.Finish(parsedStats, rowCount); err != nil {
					return fmt.Errorf("failed to finish processing: %w", err)
				}
				return nil
			},
		},
		withRowIteratorMetrics(qe.Metrics),
		withRowIteratorErrorLabels("failed to transform row", "failed to process row", ""),
		withRowIteratorReceipt(qe.Receipt),
	)
}

func rowIteratorResultParts(result *writer.RowIteratorResult) ([]*sppb.StructType_Field, map[string]any, *sppb.QueryPlan) {
	if result == nil {
		return nil, nil, nil
	}

	var fields []*sppb.StructType_Field
	if result.Metadata != nil {
		fields = result.Metadata.GetRowType().GetFields()
	}
	return fields, result.Stats.QueryStats, result.Stats.QueryPlan
}

func normalizeSpanvalueWriterError(err error) error {
	if errors.Is(err, writer.ErrEmptyColumnName) {
		return fmt.Errorf("column has no name; SQL export requires all columns to have names (consider using aliases in your query): %w", err)
	}
	return err
}
