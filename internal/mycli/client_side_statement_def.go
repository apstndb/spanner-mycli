package mycli

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"github.com/apstndb/gsqlutils/stmtkind"
	"github.com/apstndb/spanner-mycli/enums"
	planref "github.com/apstndb/spannerplan/plantree/reference"
	"github.com/cloudspannerecosystem/memefish"
	"github.com/cloudspannerecosystem/memefish/ast"
	"github.com/cloudspannerecosystem/memefish/token"
	"github.com/kballard/go-shellquote"
	"github.com/samber/lo"
	loi "github.com/samber/lo/it"
)

// clientSideStatementDescription is a human-readable part of clientSideStatementDef.
type clientSideStatementDescription struct {
	// Usage is a purpose of the statement.
	Usage string

	// Syntax is human-readable statement syntax.
	// In the following syntax, we use `<>` for a placeholder, `[]` for an optional keyword, and `{A|B|...}` for a mutually exclusive keyword.
	Syntax string

	// Note is additional information to be printed by --statement-hint, only for README.md.
	Note string
}

// fuzzyCompletionType represents what kind of candidates to provide for argument completion.
type fuzzyCompletionType int

const (
	fuzzyCompleteDatabase fuzzyCompletionType = iota + 1
	fuzzyCompleteVariable
	fuzzyCompleteTable
	fuzzyCompleteVariableValue
	fuzzyCompleteRole
	fuzzyCompleteOperation
	fuzzyCompleteView
	fuzzyCompleteIndex
	fuzzyCompleteChangeStream
	fuzzyCompleteSequence
	fuzzyCompleteModel
	fuzzyCompleteSchema
	fuzzyCompleteParam
	fuzzyCompleteSetTarget
	fuzzyCompletePlanNode
	fuzzyCompleteQueryProfile
)

func (t fuzzyCompletionType) String() string {
	switch t {
	case fuzzyCompleteDatabase:
		return "database"
	case fuzzyCompleteVariable:
		return "variable"
	case fuzzyCompleteTable:
		return "table"
	case fuzzyCompleteVariableValue:
		return "variable_value"
	case fuzzyCompleteRole:
		return "role"
	case fuzzyCompleteOperation:
		return "operation"
	case fuzzyCompleteView:
		return "view"
	case fuzzyCompleteIndex:
		return "index"
	case fuzzyCompleteChangeStream:
		return "change_stream"
	case fuzzyCompleteSequence:
		return "sequence"
	case fuzzyCompleteModel:
		return "model"
	case fuzzyCompleteSchema:
		return "schema"
	case fuzzyCompleteParam:
		return "param"
	case fuzzyCompleteSetTarget:
		return "set_target"
	case fuzzyCompletePlanNode:
		return "plan_node"
	case fuzzyCompleteQueryProfile:
		return "query_profile"
	default:
		return fmt.Sprintf("unhandled fuzzyCompletionType: %d", t)
	}
}

// fuzzyArgCompletion defines how to detect and complete an argument for a client-side statement.
type fuzzyArgCompletion struct {
	// PrefixPattern matches partial input and captures the argument being typed in group 1.
	PrefixPattern *regexp.Regexp

	// CompletionType specifies what candidates to fetch.
	CompletionType fuzzyCompletionType

	// Suffix is appended to the selected candidate after insertion (e.g., " = " for SET variable name).
	Suffix string
}

type clientSideStatementDef struct {
	// Descriptions represents human-readable descriptions.
	// It can be multiple because some clientSideStatementDef represents multiple statements in single pattern.
	Descriptions []clientSideStatementDescription

	// Pattern is a compiled regular expression for the statement.
	// It must be matched on the whole statement without semicolon, and case-insensitive.
	Pattern *regexp.Regexp

	// HandleGroups holds a handler which converts named capture groups to Statement.
	// Named groups are extracted from Pattern using namedGroups().
	HandleGroups func(groups map[string]string) (Statement, error)

	// HandleRawMCP opts an embedded language into matching Pattern before the
	// GoogleSQL separator sees its payload. The handler owns its statement
	// boundaries. Ordinary CLI dispatch continues to use HandleGroups.
	HandleRawMCP func(groups map[string]string) (Statement, error)

	// MCPCommentPrefixes can separate a raw command from its payload
	// without whitespace. Line comment syntax differs between languages.
	MCPCommentPrefixes []string

	// Completion defines optional fuzzy argument completion for this statement.
	// When non-nil, each entry's PrefixPattern is tried against partial input to detect argument completion.
	Completion []fuzzyArgCompletion
}

// namedGroups extracts named capture groups from a regexp match into a map.
func namedGroups(re *regexp.Regexp, match []string) map[string]string {
	groups := make(map[string]string, len(match)-1)
	for i, name := range re.SubexpNames() {
		if i > 0 && name != "" {
			groups[name] = match[i]
		}
	}
	return groups
}

var schemaObjectsReStr = strings.Join(slices.Collect(loi.Map(slices.Values([]string{
	"SCHEMA",
	"DATABASE",
	"PLACEMENT",
	"PROTO BUNDLE",
	"TABLE",
	"QUEUE",
	"INDEX",
	"SEARCH INDEX",
	"VIEW",
	"CHANGE STREAM",
	"ROLE",
	"SEQUENCE",
	"MODEL",
	"VECTOR INDEX",
	"PROPERTY GRAPH",
}), func(s string) string {
	return strings.ReplaceAll(s, " ", `\s+`)
})), "|")

var whitespaceRe = regexp.MustCompile(`\s+`)

var clientSideStatementDefs = []*clientSideStatementDef{
	// Database
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Switch database`,
				Syntax: `USE <database> [ROLE <role>]`,
				Note:   `The role you set is used for accessing with [fine-grained access control](https://cloud.google.com/spanner/docs/fgac-about).`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^USE\s+(?P<database>[^\s]+)(?:\s+ROLE\s+(?P<role>.+))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &UseStatement{Database: unquoteIdentifier(groups["database"]), Role: unquoteIdentifier(groups["role"])}, nil
		},
		Completion: []fuzzyArgCompletion{
			{
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*USE\s+(\S+)\s+ROLE\s+(\S*)$`),
				CompletionType: fuzzyCompleteRole,
			},
			{
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*USE\s+(\S*)$`),
				CompletionType: fuzzyCompleteDatabase,
			},
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Detach from database`,
				Syntax: `DETACH`,
				Note:   `Switch to detached mode, disconnecting from the current database.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^DETACH$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &DetachStatement{}, nil
		},
	},
	{
		// DROP DATABASE is not native Cloud Spanner statement
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Drop database`,
				Syntax: `DROP DATABASE <database>`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^DROP\s+DATABASE\s+(?P<database>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &DropDatabaseStatement{DatabaseId: unquoteIdentifier(groups["database"])}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*DROP\s+DATABASE\s+(\S*)$`),
			CompletionType: fuzzyCompleteDatabase,
		}},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `List databases`,
				Syntax: `SHOW DATABASES`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+DATABASES$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowDatabasesStatement{}, nil
		},
	},
	// Schema
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show DDL of the schema object`,
				Syntax: `SHOW CREATE <type> <fqn>`,
			},
		},
		Pattern: regexp.MustCompile(fmt.Sprintf(`(?is)^SHOW\s+CREATE\s+(?P<type>%s)\s+(?P<fqn>.+)$`, schemaObjectsReStr)),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			objectType := strings.ToUpper(whitespaceRe.ReplaceAllString(groups["type"], " "))
			schema, name, err := parseSchemaAndName(groups["fqn"])
			if err != nil {
				return nil, fmt.Errorf("invalid object name in SHOW CREATE %s: %w", objectType, err)
			}
			return &ShowCreateStatement{ObjectType: objectType, Schema: schema, Name: name}, nil
		},
		Completion: []fuzzyArgCompletion{
			{
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+CREATE\s+CHANGE\s+STREAM\s+(\S*)$`),
				CompletionType: fuzzyCompleteChangeStream,
			},
			{
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+CREATE\s+TABLE\s+(\S*)$`),
				CompletionType: fuzzyCompleteTable,
			},
			{
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+CREATE\s+VIEW\s+(\S*)$`),
				CompletionType: fuzzyCompleteView,
			},
			{
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+CREATE\s+INDEX\s+(\S*)$`),
				CompletionType: fuzzyCompleteIndex,
			},
			{
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+CREATE\s+SEQUENCE\s+(\S*)$`),
				CompletionType: fuzzyCompleteSequence,
			},
			{
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+CREATE\s+MODEL\s+(\S*)$`),
				CompletionType: fuzzyCompleteModel,
			},
			{
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+CREATE\s+SCHEMA\s+(\S*)$`),
				CompletionType: fuzzyCompleteSchema,
			},
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `List tables`,
				Syntax: `SHOW TABLES [<schema>]`,
				Note:   `If schema is not provided, the default schema is used`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+TABLES(?:\s+(?P<schema>.+))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			var schema string
			if groups["schema"] != "" {
				var err error
				schema, err = parseIdentifierArg(groups["schema"])
				if err != nil {
					return nil, fmt.Errorf("invalid schema name in SHOW TABLES: %w", err)
				}
			}
			return &ShowTablesStatement{Schema: schema}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+TABLES\s+(\S*)$`),
			CompletionType: fuzzyCompleteSchema,
		}},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `List change streams`,
				Syntax: `SHOW CHANGE STREAMS`,
				Note:   "Columns are Schema, Name, and All (TRUE if the stream tracks the entire database). Use `SHOW CREATE CHANGE STREAM <name>` for configuration.",
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+CHANGE\s+STREAMS$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowChangeStreamsStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show columns`,
				Syntax: `SHOW COLUMNS FROM <table_fqn>`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^(?:SHOW\s+COLUMNS\s+FROM)\s+(?P<table>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			schema, table, err := parseSchemaAndName(groups["table"])
			if err != nil {
				return nil, fmt.Errorf("invalid table name in SHOW COLUMNS: %w", err)
			}
			return &ShowColumnsStatement{Schema: schema, Table: table}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+COLUMNS\s+FROM\s+(\S*)$`),
			CompletionType: fuzzyCompleteTable,
		}},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show foreign keys`,
				Syntax: `SHOW FOREIGN KEYS FROM <table_fqn>`,
				Note:   `Lists incoming and outgoing foreign keys with visible column pairs in child key order, one row per constraint. referenced_constraint_name identifies the parent primary or unique constraint. Permissions can hide constraints or pairs. Omit the schema for the dialect's default schema.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+FOREIGN\s+KEYS\s+FROM\s+(?P<table>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			schema, table, err := parseSchemaAndName(groups["table"])
			if err != nil {
				return nil, fmt.Errorf("invalid table name in SHOW FOREIGN KEYS: %w", err)
			}
			return &ShowForeignKeysStatement{Schema: schema, Table: table}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+FOREIGN\s+KEYS\s+FROM\s+(\S*)$`),
			CompletionType: fuzzyCompleteTable,
		}},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show indexes`,
				Syntax: `SHOW INDEX FROM <table_fqn>`,
				Note:   `Options lists visible name=value pairs in name order, separated by commas. NULL when no options are visible or the server lacks INDEX_OPTIONS.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+(?:INDEX|INDEXES|KEYS)\s+FROM\s+(?P<table>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			schema, table, err := parseSchemaAndName(groups["table"])
			if err != nil {
				return nil, fmt.Errorf("invalid table name in SHOW INDEX: %w", err)
			}
			return &ShowIndexStatement{Schema: schema, Table: table}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+(?:INDEX|INDEXES|KEYS)\s+FROM\s+(\S*)$`),
			CompletionType: fuzzyCompleteTable,
		}},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `SHOW DDLs`,
				Syntax: `SHOW DDLS`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+DDLS$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowDdlsStatement{}, nil
		},
	},
	// DUMP statements for database export
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Export database DDL and data as SQL statements`,
				Syntax: `DUMP DATABASE`,
				Note:   `Exports DDL plus BASE TABLE data from the default schema and named schemas. Views and synonyms are omitted from data. Catalog, column, and row reads share one read-only transaction. Requires spanner.databases.getDdl; that admin RPC is a fresh GetDatabaseDdl call and is not timestamp-bound to the dump transaction. When the admin response includes proto descriptors, prepends SET PROTO_DESCRIPTORS before rewritten DDL. CLI_DUMP_CYCLIC_MODE defaults to REJECT for populated cyclic FK/interleave groups, including all-NULL or row-acyclic data. Opt-in MUTATE pre-encodes all cyclic groups before output, then emits one unsplit transaction per populated group. No service-quota prediction or globally atomic restore; earlier work may remain committed.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^DUMP\s+DATABASE$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &DumpDatabaseStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Export database DDL only as SQL statements`,
				Syntax: `DUMP SCHEMA`,
				Note:   `Exports a fresh GetDatabaseDdl response as SQL. Requires spanner.databases.getDdl. When the admin response includes proto descriptors, prepends SET PROTO_DESCRIPTORS so CREATE PROTO BUNDLE replay is self-contained.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^DUMP\s+SCHEMA$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &DumpSchemaStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Export specific tables as SQL statements`,
				Syntax: `DUMP TABLES <table1> [, <table2>, ...]`,
				Note:   "Table names are `[<schema>.]<table>`. Data only; no constraint changes or implicit inclusion of other tables. Invalid names are rejected before GetDatabaseDdl. Requires spanner.databases.getDdl only when a selected interleaved child has another selected BASE TABLE whose name matches the catalog parent basename. CLI_DUMP_CYCLIC_MODE defaults to REJECT; opt-in MUTATE pre-encodes selected cyclic groups and emits one unsplit transaction per populated group. Omitted parents and prerequisite target rows remain caller responsibilities. No service-quota prediction; earlier restore work may remain committed.",
			},
			{
				Usage:  `Export tables matching GoogleSQL LIKE/EXCEPT patterns`,
				Syntax: `DUMP TABLES LIKE <string> [, <string> ...] [EXCEPT <string> [, <string> ...]]`,
				Note:   `STRING literals only (including raw and triple-quoted). SQL-literal escaping is applied first; then native case-sensitive LIKE treats % and _ as wildcards and \\ as the escape. Patterns match IF(TABLE_SCHEMA='', TABLE_NAME, CONCAT(TABLE_SCHEMA, '.', TABLE_NAME)), not a reconstructed identifier. LIKE patterns are unioned; EXCEPT subtracts from that set or from all base tables. Empty '' is a real pattern. Zero matches is an error. Data only; omitted INTERLEAVE/FK parents are not added. Quoted identifiers named LIKE or EXCEPT stay exact-list names.`,
			},
			{
				Usage:  `Export all base tables except those matching GoogleSQL LIKE patterns`,
				Syntax: `DUMP TABLES EXCEPT <string> [, <string> ...]`,
				Note:   `Same matching and safety rules as DUMP TABLES LIKE. DUMP DATABASE remains the no-selector all-tables command.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^DUMP\s+TABLES\s+(?P<tables>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			stmt, err := parseDumpTablesTail(groups["tables"])
			if err != nil {
				return nil, fmt.Errorf("invalid DUMP TABLES selector: %w", err)
			}
			return stmt, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*DUMP\s+TABLES\s+(?:.*,\s*)?(\S*)$`),
			CompletionType: fuzzyCompleteTable,
		}},
	},
	// Operations
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show schema update operations`,
				Syntax: `SHOW SCHEMA UPDATE OPERATIONS`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+SCHEMA\s+UPDATE\s+OPERATIONS$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowSchemaUpdateOperations{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show specific operation (async)`,
				Syntax: `SHOW OPERATION <operation-id-or-name> [ASYNC|SYNC]`,
				Note:   `Attach to and monitor a specific Long Running Operation by its operation ID or full operation name. ASYNC (default) returns current status, SYNC monitors the operation until it completes.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+OPERATION\s+(?P<operation>.+?)(?:\s+(?P<mode>SYNC|ASYNC))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			operationId := unquoteString(groups["operation"])
			mode := strings.ToUpper(groups["mode"])
			if mode == "" {
				mode = "ASYNC" // Default to ASYNC mode
			}
			return &ShowOperationStatement{OperationId: operationId, Mode: mode}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+OPERATION\s+(\S*)$`),
			CompletionType: fuzzyCompleteOperation,
		}},
	},
	// Split Points
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  "Add split points",
				Syntax: "ADD SPLIT POINTS [EXPIRED AT <timestamp>] {TABLE|INDEX} <fqn> (<key>, ...) [TableKey (<key>, ...)] ...",
				Note:   "TableKey is valid only for INDEX entries.",
			},
		},
		Pattern: regexp.MustCompile(`(?is)^ADD\s+SPLIT\s+POINTS\s+(?P<body>.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			points, err := parseAddSplitPointsBody(groups["body"])
			if err != nil {
				return nil, err
			}

			return &AddSplitPointsStatement{
				SplitPoints: points,
			}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  "Drop split points",
				Syntax: "DROP SPLIT POINTS {TABLE|INDEX} <fqn> (<key>, ...) [TableKey (<key>, ...)] ...",
				Note:   "TableKey is valid only for INDEX entries.",
			},
		},
		Pattern: regexp.MustCompile(`(?is)^DROP\s+SPLIT\s+POINTS\s+(?P<body>.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			points, err := parseDropSplitPointsBody(groups["body"])
			if err != nil {
				return nil, err
			}

			return &AddSplitPointsStatement{
				SplitPoints: points,
			}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  "Show split points",
				Syntax: "SHOW SPLIT POINTS",
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+SPLIT\s+POINTS$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowSplitPointsStatement{}, nil
		},
	},
	// Protocol Buffers
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show local proto descriptors`,
				Syntax: `SHOW LOCAL PROTO`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+LOCAL\s+PROTO$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowLocalProtoStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show remote proto bundle`,
				Syntax: `SHOW REMOTE PROTO`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+REMOTE\s+PROTO$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowRemoteProtoStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Pull remote proto descriptors`,
				Syntax: `PULL REMOTE PROTO {ALL|<type>|(<type> [, <type>]...)}`,
				Note:   `Loads selected remote PROTO/ENUM files and their import closure into the local descriptor store. Prefers remote files and reuses matching local imports. Nested names still load the whole containing file. Does not delete complete local types or submit remote DDL. Uses a fresh Admin GetDatabaseDdl read. Returns SHOW LOCAL PROTO rows for the selected roots.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^PULL\s+REMOTE\s+PROTO(?:\s+(?P<args>.*))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return parsePullRemoteProto(groups["args"])
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Manipulate PROTO BUNDLE`,
				Syntax: `SYNC PROTO BUNDLE [{[RECURSIVE] UPSERT|DELETE} (<type> ...)]...`,
				Note:   `RECURSIVE modifies only the following UPSERT and expands lexically nested local messages/enums. It is not native Spanner syntax and does not follow references or imports.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SYNC\s+PROTO\s+BUNDLE(?:\s+(?P<args>.*))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return parseSyncProtoBundle(groups["args"])
		},
	},
	// TRUNCATE TABLE
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Truncate table`,
				Syntax: `TRUNCATE TABLE <table_fqn>`,
				Note:   `Only rows are deleted. Note: Non-atomically because executed as a [partitioned DML statement](https://cloud.google.com/spanner/docs/dml-partitioned?hl=en).`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^TRUNCATE\s+TABLE\s+(?P<table>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			schema, table, err := parseSchemaAndName(groups["table"])
			if err != nil {
				return nil, fmt.Errorf("invalid table name in TRUNCATE TABLE: %w", err)
			}
			return &TruncateTableStatement{Schema: schema, Table: table}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*TRUNCATE\s+TABLE\s+(\S*)$`),
			CompletionType: fuzzyCompleteTable,
		}},
	},
	// EXPLAIN & EXPLAIN ANALYZE
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show execution plan without execution`,
				Syntax: `EXPLAIN [FORMAT=<format>] [WIDTH=<width>] [PRINT=<preset-or-sections>] <sql>`,
				Note:   "Options can be in any order. Spaces are not allowed before or after the `=`.",
			},
			{
				Usage:  `Execute query and show execution plan with profile`,
				Syntax: `EXPLAIN ANALYZE [FORMAT=<format>] [WIDTH=<width>] [PRINT=<preset-or-sections>] <sql>`,
				Note:   "Options can be in any order. Spaces are not allowed before or after the `=`.",
			},
			{
				Usage:  `Show EXPLAIN [ANALYZE] of the last query without execution`,
				Syntax: `EXPLAIN [ANALYZE] [FORMAT=<format>] [WIDTH=<width>] [PRINT=<preset-or-sections>] LAST QUERY`,
				Note:   "Options can be in any order. Spaces are not allowed before or after the `=`.",
			},
		},
		// EXPLAIN statement pattern:
		// - (?is): case-insensitive, dot matches newline
		// - ^EXPLAIN\s+: start with EXPLAIN keyword
		// - (?P<analyze>ANALYZE\s+)?: optional ANALYZE keyword
		// - (?P<options>(?:(?:FORMAT|WIDTH|PRINT|LAST|QUERY)(?:=\S*)?(?:\s+|$))*)): options with format/width/print/last/query
		// - (?P<query>.*|): optional query text or empty string
		// - $: end of string
		Pattern: regexp.MustCompile(`(?is)^EXPLAIN\s+(?P<analyze>ANALYZE\s+)?(?P<options>(?:(?:FORMAT|WIDTH|PRINT|LAST|QUERY)(?:=\S*)?(?:\s+|$))*)(?P<query>.*|)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			isAnalyze := groups["analyze"] != ""
			options, err := parseExplainOptions(groups["options"])
			if err != nil {
				return nil, fmt.Errorf("invalid EXPLAIN%s: %w", lo.Ternary(isAnalyze, " ANALYZE", ""), err)
			}

			var format enums.ExplainFormat
			if formatStr, ok := options["FORMAT"]; ok {
				if formatStr == nil || *formatStr == "" {
					return nil, fmt.Errorf("invalid FORMAT option, expected FORMAT=<format>")
				}
				format, err = enums.ExplainFormatString(*formatStr)
				if err != nil {
					return nil, fmt.Errorf("invalid EXPLAIN%s: %w", lo.Ternary(isAnalyze, " ANALYZE", ""), err)
				}
			}

			var width int64
			if widthStr, ok := options["WIDTH"]; ok {
				if widthStr == nil || *widthStr == "" {
					return nil, fmt.Errorf("invalid WIDTH option, expected WIDTH=<width>")
				}
				width, err = strconv.ParseInt(*widthStr, 10, 64)
				if err != nil {
					return nil, fmt.Errorf("invalid WIDTH option value: %q, expected a positive integer. Error: %w", *widthStr, err)
				}
				if width <= 0 {
					return nil, fmt.Errorf("invalid WIDTH option value: %d, expected a positive integer", width)
				}
			}

			var printSections *planref.PrintSections
			if printStr, ok := options["PRINT"]; ok {
				if printStr == nil {
					return nil, fmt.Errorf("invalid PRINT option, expected PRINT=<preset-or-sections>")
				}
				sections, err := planref.ParsePrintSections(*printStr)
				if err != nil {
					return nil, fmt.Errorf("invalid PRINT option value: %w", err)
				}
				printSections = planref.NewPrintSections(sections...)
			}

			// expectLabel enforces <name> is not appeared as <name>=<value> form.
			expectLabel := func(options map[string]*string, name string) (bool, error) {
				v, ok := options[name]
				if v != nil {
					return false, fmt.Errorf(`invalid option %s=%s, %s must be specified without a value (e.g., EXPLAIN LAST QUERY)`, name, *v, name)
				}
				return ok, nil
			}

			hasLastOption, err := expectLabel(options, "LAST")
			if err != nil {
				return nil, err
			}

			hasQueryOption, err := expectLabel(options, "QUERY")
			if err != nil {
				return nil, err
			}

			query := groups["query"]
			if hasLastOption && hasQueryOption {
				if strings.TrimSpace(query) != "" {
					return nil, fmt.Errorf(`invalid string after LAST QUERY: %q. Correct syntax: EXPLAIN [ANALYZE] [options] LAST QUERY`, query)
				}

				return &ExplainLastQueryStatement{Analyze: isAnalyze, Format: format, Width: width, PrintSections: printSections}, nil
			}

			if strings.TrimSpace(query) == "" && (!hasLastOption || !hasQueryOption) {
				return nil, fmt.Errorf("missing SQL query or 'LAST QUERY' for EXPLAIN%s statement", lo.Ternary(isAnalyze, " ANALYZE", ""))
			}

			isDML := stmtkind.IsDMLLexical(query)
			switch {
			case isAnalyze && isDML:
				return &ExplainAnalyzeDmlStatement{Dml: query, Format: format, Width: width, PrintSections: printSections}, nil
			case isAnalyze:
				return &ExplainAnalyzeStatement{Query: query, Format: format, Width: width, PrintSections: printSections}, nil
			default:
				return &ExplainStatement{Explain: query, IsDML: isDML, Format: format, Width: width, PrintSections: printSections}, nil
			}
		},
	},
	// SHOW PLAN NODE
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show the specific raw plan node from the last cached query plan`,
				Syntax: `SHOW PLAN NODE <node_id>`,
				Note:   `Requires a preceding query or EXPLAIN ANALYZE.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+PLAN\s+NODE\s+(?P<node_id>\d+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			nodeIDStr := groups["node_id"]
			nodeID, err := strconv.ParseInt(nodeIDStr, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("invalid node ID: %q. Node ID must be an integer", nodeIDStr)
			}
			return &ShowPlanNodeStatement{NodeID: int(nodeID)}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+PLAN\s+NODE\s+(\d*)$`),
			CompletionType: fuzzyCompletePlanNode,
		}},
	},
	// SHOW LAST QUERY PLAN — ProtoJSON or ProtoJSON-equivalent YAML export of the cached plan
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Export the last cached query plan as ProtoJSON or ProtoJSON-equivalent YAML`,
				Syntax: `SHOW LAST QUERY PLAN [WITH STATS] [INTO <path>]`,
				Note:   `Writes YAML for .yaml/.yml paths and ProtoJSON otherwise. Quoted paths are supported. Requires a preceding query or EXPLAIN ANALYZE. Intended for external plan viewers; not a stable versioned contract.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+LAST\s+QUERY\s+PLAN(?P<with_stats>\s+WITH\s+STATS)?(?:\s+INTO\s+(?P<path>.+))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			var intoPath string
			rawPath := strings.TrimSpace(groups["path"])
			if groups["path"] != "" && rawPath == "" {
				return nil, errors.New("invalid INTO path: empty destination")
			}
			if rawPath != "" {
				// Preserve a legacy single-token path verbatim. In particular,
				// shellquote.Split treats backslashes as escapes, which would turn a
				// Windows path such as C:\tmp\plan.yaml into C:tmpplan.yaml.
				if strings.ContainsAny(rawPath, " \t\r\n\"'") {
					paths, err := shellquote.Split(rawPath)
					if err != nil {
						return nil, fmt.Errorf("invalid INTO path: %w", err)
					}
					if len(paths) != 1 {
						return nil, fmt.Errorf("invalid INTO path: expected one destination, got %d", len(paths))
					}
					intoPath = paths[0]
				} else {
					intoPath = rawPath
				}
				if strings.TrimSpace(intoPath) == "" {
					return nil, errors.New("invalid INTO path: empty destination")
				}
			}
			return &ShowLastQueryPlanStatement{
				WithStats: strings.TrimSpace(groups["with_stats"]) != "",
				IntoPath:  intoPath,
			}, nil
		},
	},
	// DESCRIBE
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show result shape without execution`,
				Syntax: `DESCRIBE <sql>`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^DESCRIBE\s+(?P<sql>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			isDML := stmtkind.IsDMLLexical(groups["sql"])
			switch {
			case isDML:
				return &DescribeStatement{Statement: groups["sql"], IsDML: true}, nil
			default:
				return &DescribeStatement{Statement: groups["sql"]}, nil
			}
		},
	},

	// Partitioned DML
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Partitioned DML`,
				Syntax: `PARTITIONED {UPDATE|DELETE} ...`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^PARTITIONED\s+(?P<dml>.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &PartitionedDmlStatement{Dml: groups["dml"]}, nil
		},
	},

	// Partitioned Query
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show partition tokens of partition query`,
				Syntax: `PARTITION <sql>`,
				Note:   `Experimental. Each token is a complete native envelope for RUN PARTITION (smycli-part/1/...), not a bare partition token. Client-side validity is one hour.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^PARTITION\s(?P<sql>\S.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &PartitionStatement{SQL: groups["sql"]}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Run partitioned query`,
				Syntax: `RUN PARTITIONED QUERY <sql>`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^RUN\s+PARTITIONED\s+QUERY\s(?P<sql>\S.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &RunPartitionedQueryStatement{SQL: groups["sql"]}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Run a specific partition`,
				Syntax: `RUN PARTITION <token>`,
				Note:   `Experimental. The token is the complete native envelope exported by PARTITION. Requires an idle session (no live transaction or manual batch). Client-side validity is one hour. Not an authentication grant and not Java/JDBC compatible.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^RUN\s+PARTITION\s+(?P<token>'[^']*'|"[^"]*")$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &RunPartitionStatement{Token: unquoteString(groups["token"])}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Test root-partitionable`,
				Syntax: `TRY PARTITIONED QUERY <sql>`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^TRY\s+PARTITIONED\s+QUERY\s(?P<sql>\S.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &TryPartitionedQueryStatement{SQL: groups["sql"]}, nil
		},
	},
	// Transaction
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Start R/W transaction`,
				Syntax: `BEGIN RW [TRANSACTION] [ISOLATION LEVEL {SERIALIZABLE|REPEATABLE READ}] [PRIORITY {HIGH|MEDIUM|LOW}]`,
				Note:   `(spanner-cli style);  See [Request Priority](#request-priority) for details on the priority.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^BEGIN\s+RW(?:\s+TRANSACTION)?(?:\s+ISOLATION\s+LEVEL\s+(?P<isolation>SERIALIZABLE|REPEATABLE\s+READ))?(?:\s+PRIORITY\s+(?P<priority>HIGH|MEDIUM|LOW))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			isolationLevel, err := parseIsolationLevel(groups["isolation"])
			if err != nil {
				return nil, err
			}

			priority, err := parsePriority(groups["priority"])
			if err != nil {
				return nil, err
			}

			return &BeginRwStatement{IsolationLevel: isolationLevel, Priority: priority}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Start R/O transaction`,
				Syntax: `BEGIN RO [TRANSACTION] [{<seconds>|<rfc3339_timestamp>}] [PRIORITY {HIGH|MEDIUM|LOW}]`,
				Note:   "`<seconds>` and `<rfc3339_timestamp>` is used for stale read. `<rfc3339_timestamp>` must be quoted. See [Request Priority](#request-priority) for details on the priority.",
			},
		},
		Pattern: regexp.MustCompile(`(?is)^BEGIN\s+RO(?:\s+TRANSACTION)?(?:\s+(?P<timestamp>[^\s]+))?(?:\s+PRIORITY\s+(?P<priority>HIGH|MEDIUM|LOW))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			stmt := &BeginRoStatement{
				TimestampBoundType: timestampBoundUnspecified,
			}

			if groups["timestamp"] != "" {
				timestamp := unquoteString(groups["timestamp"])
				var parseTimeErr error
				var parseStalenessErr error
				if t, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
					stmt = &BeginRoStatement{
						TimestampBoundType: readTimestamp,
						Timestamp:          t,
					}
				} else {
					parseTimeErr = err
					if i, err := strconv.Atoi(timestamp); err == nil {
						stmt = &BeginRoStatement{
							TimestampBoundType: exactStaleness,
							Staleness:          time.Duration(i) * time.Second,
						}
					} else {
						parseStalenessErr = err
					}
				}
				if parseTimeErr != nil && parseStalenessErr != nil {
					return nil, fmt.Errorf("invalid ro timestamp value %q: failed to parse as RFC3339 timestamp (%v) and as seconds staleness (%v)", groups["timestamp"], parseTimeErr, parseStalenessErr)
				}
			}

			priority, err := parsePriority(groups["priority"])
			if err != nil {
				return nil, err
			}
			stmt.Priority = priority

			return stmt, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Start transaction`,
				Syntax: `BEGIN [TRANSACTION] [ISOLATION LEVEL {SERIALIZABLE|REPEATABLE READ}] [PRIORITY {HIGH|MEDIUM|LOW}]`,
				Note:   "(Spanner JDBC driver style); It respects `READONLY` system variable. See [Request Priority](#request-priority) for details on the priority.",
			},
		},
		Pattern: regexp.MustCompile(`(?is)^BEGIN(?:\s+TRANSACTION)?(?:\s+ISOLATION\s+LEVEL\s+(?P<isolation>SERIALIZABLE|REPEATABLE\s+READ))?(?:\s+PRIORITY\s+(?P<priority>HIGH|MEDIUM|LOW))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			isolationLevel, err := parseIsolationLevel(groups["isolation"])
			if err != nil {
				return nil, err
			}

			priority, err := parsePriority(groups["priority"])
			if err != nil {
				return nil, err
			}

			return &BeginStatement{IsolationLevel: isolationLevel, Priority: priority}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Commit R/W transaction or end R/O Transaction`,
				Syntax: `COMMIT [TRANSACTION]`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^COMMIT(?:\s+TRANSACTION)?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &CommitStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Create a savepoint in the current explicit transaction`,
				Syntax: `SAVEPOINT <name>`,
				Note:   "Requires `CLI_SAVEPOINT_SUPPORT=ENABLED`. Client-emulated replay, not a native Spanner savepoint. Rejected while a manual batch is open.",
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SAVEPOINT\s+(?P<name>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			name, err := parseSavepointName(groups["name"])
			if err != nil {
				return nil, err
			}
			return &SavepointStatement{Name: name}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Roll the current explicit transaction back to a savepoint`,
				Syntax: `ROLLBACK [TRANSACTION] TO [SAVEPOINT] <name>`,
				Note:   "Keeps the named savepoint. Distinct from full `ROLLBACK`/`CLOSE`.",
			},
		},
		Pattern: regexp.MustCompile(`(?is)^ROLLBACK(?:\s+TRANSACTION)?\s+TO(?:\s+SAVEPOINT)?\s+(?P<name>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			name, err := parseSavepointName(groups["name"])
			if err != nil {
				return nil, err
			}
			return &RollbackToSavepointStatement{Name: name}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Release a savepoint without undoing later work`,
				Syntax: `RELEASE [SAVEPOINT] <name>`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^RELEASE(?:\s+SAVEPOINT)?\s+(?P<name>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			name, err := parseSavepointName(groups["name"])
			if err != nil {
				return nil, err
			}
			return &ReleaseSavepointStatement{Name: name}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  "Rollback R/W transaction or end R/O transaction",
				Syntax: `ROLLBACK [TRANSACTION]`,
				Note:   "`CLOSE` can be used as a synonym of `ROLLBACK`.",
			},
		},
		Pattern: regexp.MustCompile(`(?is)^(?:ROLLBACK|CLOSE)(?:\s+TRANSACTION)?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &RollbackStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Set transaction mode`,
				Syntax: `SET TRANSACTION {READ ONLY|READ WRITE}`,
				Note:   `(Spanner JDBC driver style); Set transaction mode for the current transaction.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SET\s+TRANSACTION\s+(?P<mode>.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			isReadOnly, err := parseTransaction(groups["mode"])
			if err != nil {
				return nil, err
			}
			return &SetTransactionStatement{IsReadOnly: isReadOnly}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show transaction isolation level`,
				Syntax: `SHOW TRANSACTION ISOLATION LEVEL`,
				Note:   `Inspects the current logical transaction, including pending and SAVEPOINT recovery, without activating it. When idle, reports DEFAULT_ISOLATION_LEVEL. UNSPECIFIED means the database default; it is not a guessed server isolation.`,
			},
			{
				Usage:  `Show transaction read-only flag`,
				Syntax: `SHOW TRANSACTION READ ONLY`,
				Note:   `Inspects the current logical transaction, including pending and SAVEPOINT recovery, without activating it. When idle, reports READONLY.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+TRANSACTION(?:\s+(?P<option>.*))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			kind, err := parseShowTransactionOption(groups["option"])
			if err != nil {
				return nil, err
			}
			return &ShowTransactionStatement{Kind: kind}, nil
		},
	},
	// Batching
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Start DDL batching`,
				Syntax: `START BATCH DDL`,
			},
			{
				Usage:  `Start DML batching`,
				Syntax: `START BATCH DML`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^START\s+BATCH\s+(?P<mode>DDL|DML)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &StartBatchStatement{Mode: lo.Ternary(strings.ToUpper(groups["mode"]) == "DDL", batchModeDDL, batchModeDML)}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Run active batch`,
				Syntax: `RUN BATCH`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^RUN\s+BATCH$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &RunBatchStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Abort active batch`,
				Syntax: `ABORT BATCH [TRANSACTION]`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^ABORT\s+BATCH(?:\s+TRANSACTION)?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &AbortBatchStatement{}, nil
		},
	},
	// System Variable
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Reset all resettable session variables to their startup snapshots`,
				Syntax: `RESET ALL`,
				Note:   `Restores values captured after defaults, config, flags, and --set, before --init-command / --init-command-add. File-backed descriptors/templates, opaque graphs, connection identity, stream handles, and unimplemented placeholders are excluded. Ordinary RESET is persistent like SET: after success it retires only the targeted LOCAL undo entries.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^RESET\s+ALL$`),
		HandleGroups: func(map[string]string) (Statement, error) {
			return &ResetAllStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Reset a resettable session variable to its startup snapshot`,
				Syntax: `RESET <name>`,
				Note:   `Restores the post-default/config/flag/--set startup value of one canonical name or alias. Same exclusions, guards, and LOCAL undo rules as RESET ALL, scoped to that variable. RESET LOCAL and SET x=DEFAULT are not supported.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^RESET\s+(?P<name>\S+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			name := groups["name"]
			if strings.EqualFold(name, "LOCAL") {
				return nil, errors.New("RESET LOCAL is not supported")
			}
			return &ResetStatement{VarName: name}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*RESET\s+(\S*)$`),
			CompletionType: fuzzyCompleteVariable,
		}},
	},
	{
		// Must precede the generic `SET <name> = <value>` definition so that
		// LOCAL is consumed as a keyword rather than as a variable name.
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Set variable for the current transaction`,
				Syntax: `SET LOCAL <name> = <value>`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SET\s+LOCAL\s+(?P<name>[^\s=]+)\s*=\s*(?P<value>\S.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &SetLocalStatement{VarName: groups["name"], Value: groups["value"]}, nil
		},
		Completion: []fuzzyArgCompletion{
			{
				// Value completion: SET LOCAL <name> = <partial_value>
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SET\s+LOCAL\s+(\S+)\s*=\s*(\S*)$`),
				CompletionType: fuzzyCompleteVariableValue,
			},
			{
				// Name completion: SET LOCAL <partial_name>
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SET\s+LOCAL\s+([^\s=]*)$`),
				CompletionType: fuzzyCompleteVariable,
				Suffix:         " = ",
			},
		},
	},
	{
		Descriptions: []clientSideStatementDescription{{
			Usage:  `Set a Secure Context value for the current connection`,
			Syntax: `SET SECURE CONTEXT <name> = <string>`,
			Note:   `Adds or replaces a case-sensitive key. Requires an idle database connection. USE and DETACH clear these values. This command is omitted from interactive history. Partitioned queries are unavailable while the context is set.`,
		}},
		Pattern: regexp.MustCompile(`(?is)^SET\s+SECURE\s+CONTEXT\s+(?P<key>[a-z_][a-z0-9_]*)\s*=\s*(?P<value>.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return parseSetSecureContext(groups["key"], groups["value"])
		},
	},
	{
		Descriptions: []clientSideStatementDescription{{
			Usage:  `Show Secure Context keys and values`,
			Syntax: `SHOW SECURE CONTEXT`,
		}},
		Pattern: regexp.MustCompile(`(?i)^SHOW\s+SECURE\s+CONTEXT$`),
		HandleGroups: func(_ map[string]string) (Statement, error) {
			return &ShowSecureContextStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{{
			Usage:  `Remove Secure Context values for the current connection`,
			Syntax: `UNSET SECURE CONTEXT [<name>]`,
			Note:   `Removes a case-sensitive key if present. Omit the key to remove all values set by SET SECURE CONTEXT. Requires an idle database connection.`,
		}},
		Pattern: regexp.MustCompile(`(?i)^UNSET\s+SECURE\s+CONTEXT(?:\s+(?P<key>[a-z_][a-z0-9_]*))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &UnsetSecureContextStatement{Key: groups["key"]}, nil
		},
	},
	// Query Parameter
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Set type query parameter`,
				Syntax: `SET PARAM <name> <type>`,
				Note:   `Names are case-insensitive. Later SET PARAM of the same logical name keeps the first stored spelling.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SET\s+PARAM\s+(?P<name>[^\s=]+)\s*(?P<type>[^=]*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &SetParamTypeStatement{Name: groups["name"], Type: groups["type"]}, nil
		},
		Completion: []fuzzyArgCompletion{{
			// Name completion: SET PARAM <partial_name>. Whitespace after
			// PARAM is required: without it (input "SET PARAM"), the argument
			// group would start immediately after the M and the completion
			// would be glued into "SET PARAMname". Bare "SET PARAM" instead
			// falls through to the generic SET target completion, which
			// re-completes the PARAM token itself.
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*SET\s+PARAM\s+([^\s=]*)$`),
			CompletionType: fuzzyCompleteParam,
			Suffix:         " ",
		}},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Set variable`,
				Syntax: `SET <name> = <value>`,
			},
		},
		// The name group is [^\s=]*[^\s+=] (not [^\s=]+) so that it cannot end
		// with "+": otherwise "SET x+=1" (no spaces around +=) would match here
		// with name "x+" and shadow the SET <name> += <value> definition below.
		Pattern: regexp.MustCompile(`(?is)^SET\s+(?P<name>[^\s=]*[^\s+=])\s*=\s*(?P<value>\S.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			if err := rejectSetKeywordAsVarName(groups["name"]); err != nil {
				return nil, err
			}
			return &SetStatement{VarName: groups["name"], Value: groups["value"]}, nil
		},
		Completion: []fuzzyArgCompletion{
			{
				// Value completion: SET <name> = <partial_value>
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SET\s+(\S+)\s*=\s*(\S*)$`),
				CompletionType: fuzzyCompleteVariableValue,
			},
			{
				// Target completion: SET <partial_name>. Candidates are the
				// system variables plus the PARAM keyword in one list, so
				// bare `SET ` offers everything and a partial "PARAM" token
				// (including bare "SET PARAM" without a trailing space)
				// completes to "SET PARAM ". The PARAM item overrides the
				// " = " suffix per-item (fzfItem.Suffix).
				PrefixPattern:  regexp.MustCompile(`(?i)^\s*SET\s+([^\s=]*)$`),
				CompletionType: fuzzyCompleteSetTarget,
				Suffix:         " = ",
			},
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Add value to variable`,
				Syntax: `SET <name> += <value>`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SET\s+(?P<name>[^\s+=]+)\s*\+=\s*(?P<value>\S.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			if err := rejectSetKeywordAsVarName(groups["name"]); err != nil {
				return nil, err
			}
			return &SetAddStatement{VarName: groups["name"], Value: groups["value"]}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show variables`,
				Syntax: `SHOW VARIABLES`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+VARIABLES$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowVariablesStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show variable`,
				Syntax: `SHOW VARIABLE <name>`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+VARIABLE\s+(?P<name>.+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowVariableStatement{VarName: groups["name"]}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+VARIABLE\s+(\S*)$`),
			CompletionType: fuzzyCompleteVariable,
		}},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Set value query parameter`,
				Syntax: `SET PARAM <name> = <value>`,
				Note:   `Names are case-insensitive. Later SET PARAM of the same logical name keeps the first stored spelling. Binding uses the first SQL occurrence's spelling without rewriting the statement. Direct parameter and STRUCT field references copy the current typed value.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SET\s+PARAM\s+(?P<name>[^\s=]+)\s*=\s*(?P<value>.*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &SetParamValueStatement{Name: groups["name"], Value: groups["value"]}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show query parameters`,
				Syntax: `SHOW PARAMS`,
				Note:   `Lists names, kinds, and types without values. Use SHOW PARAM <name> to inspect a value.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+PARAMS$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowParamsStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{{
			Usage:  `Show query parameter`,
			Syntax: `SHOW PARAM <name>`,
			Note:   `Shows the type and abbreviated value of one parameter. Names are case-insensitive.`,
		}},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+PARAM\s+(?P<name>\S+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowParamStatement{Name: groups["name"]}, nil
		},
		Completion: []fuzzyArgCompletion{{PrefixPattern: regexp.MustCompile(`(?i)^\s*SHOW\s+PARAM\s+(\S*)$`), CompletionType: fuzzyCompleteParam}},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Unset query parameter`,
				Syntax: `UNSET PARAM <name>`,
				Note:   `Names are case-insensitive; UNSET removes the logical parameter.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^UNSET\s+PARAM\s+(?P<name>\S+)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &UnsetParamStatement{Name: groups["name"]}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*UNSET\s+PARAM\s+(\S*)$`),
			CompletionType: fuzzyCompleteParam,
		}},
	},
	// Mutation
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Perform write mutations`,
				Syntax: `MUTATE <table_fqn> {INSERT|UPDATE|REPLACE|INSERT_OR_UPDATE} ...`,
			},
			{
				Usage:  `Perform delete mutations`,
				Syntax: `MUTATE <table_fqn> DELETE ...`,
			},
			{
				Usage:  `Send a queue message`,
				Syntax: `MUTATE <queue> SEND (key => <key>, payload => <literal> [, deliver_time => <timestamp_literal>])`,
				Note:   `One primary key in schema order; requires a queue-capable server.`,
			},
			{
				Usage:  `Acknowledge a queue message`,
				Syntax: `MUTATE <queue> ACK (key => <key> [, ignore_not_found => <bool>])`,
				Note:   `Missing messages fail by default; ignore_not_found defaults to FALSE.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^MUTATE(?:\s+(?P<rest>.*))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return parseMutateArgs(groups["rest"])
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*MUTATE\s+(\S*)$`),
			CompletionType: fuzzyCompleteTable,
		}},
	},
	// Query Profiles
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show sampled query plans`,
				Syntax: `SHOW QUERY PROFILES`,
				Note:   `EARLY EXPERIMENTAL`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+QUERY\s+PROFILES$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ShowQueryProfilesStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show the single sampled query plan`,
				Syntax: `SHOW QUERY PROFILE <fingerprint>`,
				Note:   `EARLY EXPERIMENTAL`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+QUERY\s+PROFILE(?:\s+(?P<fingerprint>.*))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			fprint, err := parseQueryFingerprint("SHOW QUERY PROFILE", groups["fingerprint"])
			if err != nil {
				return nil, err
			}
			return &ShowQueryProfileStatement{Fprint: fprint}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+QUERY\s+PROFILE\s+(-?\d*)$`),
			CompletionType: fuzzyCompleteQueryProfile,
		}},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show estimated query latency percentiles over the last hour`,
				Syntax: `SHOW QUERY STATS <fingerprint>`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+QUERY\s+STATS(?:\s+(?P<fingerprint>.*))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			fprint, err := parseQueryFingerprint("SHOW QUERY STATS", groups["fingerprint"])
			if err != nil {
				return nil, err
			}
			return &ShowQueryStatsStatement{Fprint: fprint}, nil
		},
		Completion: []fuzzyArgCompletion{{
			PrefixPattern:  regexp.MustCompile(`(?i)^\s*SHOW\s+QUERY\s+STATS\s+([+-]?\d*)$`),
			CompletionType: fuzzyCompleteQueryProfile,
		}},
	},
	// CLI control
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show statement history`,
				Syntax: `SHOW HISTORY`,
				Note:   `Lists recorded statements oldest first. Interactive sessions use the live readline history; noninteractive sessions read CLI_HISTORY_FILE.`,
			},
			{
				Usage:  `Show recent statement history`,
				Syntax: `SHOW HISTORY LIMIT <n>`,
				Note:   `LIMIT n returns the n most recent statements, oldest first within the window.`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^SHOW\s+HISTORY(?:\s+LIMIT\s+(?P<n>\d+))?$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			nStr := strings.TrimSpace(groups["n"])
			if nStr == "" {
				return &ShowHistoryStatement{}, nil
			}
			n, err := strconv.Atoi(nStr)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("LIMIT must be a positive integer")
			}
			return &ShowHistoryStatement{Limit: n}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show help`,
				Syntax: `HELP`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^HELP$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &HelpStatement{}, nil
		},
	},
	{
		// HELP VARIABLES is a System Variable statement, but placed here because of ordering in HELP
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Show help for variables`,
				Syntax: `HELP VARIABLES`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^HELP\s+VARIABLES$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &HelpVariablesStatement{}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{Usage: `Show help for a variable or task (OUTPUT or KEYS)`, Syntax: `HELP <name>`},
		},
		Pattern: regexp.MustCompile(`(?is)^HELP\s+(?P<topic>[A-Z_][A-Z_0-9]*)$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &HelpTopicStatement{Topic: strings.ToUpper(groups["topic"])}, nil
		},
	},
	{
		Descriptions: []clientSideStatementDescription{
			{
				Usage:  `Exit CLI`,
				Syntax: `EXIT`,
			},
		},
		Pattern: regexp.MustCompile(`(?is)^EXIT$`),
		HandleGroups: func(groups map[string]string) (Statement, error) {
			return &ExitStatement{}, nil
		},
	},
	// The optional statement families GEMINI/LLM, CQL, and BIGQUERY were all
	// extracted into internal/mycli/feature/{llm,cql,bigquery} (#778). Their defs
	// are appended after this core table in feature/all.All() order (llm, cql,
	// bigquery), so dispatch order and generated statement help stay byte-identical
	// across the move.
}

// Helper functions for HandleGroups implementations

// rejectSetKeywordAsVarName rejects PARAM as a variable name in the generic
// SET definitions. PARAM is a statement keyword: reaching a generic SET
// handler with it means the input did not fit the dedicated SET PARAM
// definitions (e.g. "SET PARAM=1", a typo for SET PARAM <name> = <value>),
// and reporting the dedicated syntax is more helpful than failing later with
// "unknown variable name: PARAM".
// Note: LOCAL is deliberately NOT rejected; `SET LOCAL = "3"` sets a variable
// named LOCAL (codified in TestBuildStatement since SET LOCAL support).
func rejectSetKeywordAsVarName(name string) error {
	if strings.EqualFold(name, "PARAM") {
		return errors.New("invalid SET PARAM syntax: expected SET PARAM <name> <type> or SET PARAM <name> = <value>")
	}
	return nil
}

func parseTransaction(s string) (isReadOnly bool, err error) {
	if !transactionRe.MatchString(s) {
		return false, fmt.Errorf(`must be "READ ONLY" or "READ WRITE", but: %q`, s)
	}

	submatch := transactionRe.FindStringSubmatch(s)
	return submatch[1] != "", nil
}

func parseShowTransactionOption(s string) (showTransactionKind, error) {
	option := strings.ToUpper(strings.Join(strings.Fields(s), " "))
	switch option {
	case "ISOLATION LEVEL":
		return showTransactionIsolationLevel, nil
	case "READ ONLY":
		return showTransactionReadOnly, nil
	case "":
		return 0, errors.New("syntax error: missing TRANSACTION option, expected ISOLATION LEVEL or READ ONLY")
	default:
		return 0, fmt.Errorf("invalid TRANSACTION option %q, expected ISOLATION LEVEL or READ ONLY", strings.TrimSpace(s))
	}
}

func parsePullRemoteProto(s string) (Statement, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("expected ALL or a proto type name")
	}

	p := &memefish.Parser{Lexer: &memefish.Lexer{
		File: &token.File{
			Buffer: s,
		},
	}}
	if err := p.NextToken(); err != nil {
		return nil, err
	}

	if syncProtoTokenIs(p.Token, "ALL") {
		if err := p.NextToken(); err != nil {
			return nil, err
		}
		if p.Token.Kind != token.TokenEOF {
			return nil, fmt.Errorf("unexpected input after ALL: %q", syncProtoTokenText(p.Token))
		}
		return &PullRemoteProtoStatement{All: true}, nil
	}

	var names []string
	if p.Token.Kind == "(" {
		parsed, err := parseParenthesizedProtoNames(p)
		if err != nil {
			return nil, err
		}
		if p.Token.Kind != token.TokenEOF {
			return nil, fmt.Errorf("unexpected input after proto type list: %q", syncProtoTokenText(p.Token))
		}
		names = parsed
	} else {
		expr, err := parseMemefishExpr("", s)
		if err != nil {
			return nil, err
		}
		name, err := exprToFullName(expr)
		if err != nil {
			return nil, err
		}
		names = []string{name}
	}

	names = uniqFullNames(names)
	if len(names) == 0 {
		return nil, errors.New("empty proto type list")
	}
	return &PullRemoteProtoStatement{Names: names}, nil
}

func parseSyncProtoBundle(s string) (Statement, error) {
	p := &memefish.Parser{Lexer: &memefish.Lexer{
		File: &token.File{
			Buffer: s,
		},
	}}
	err := p.NextToken()
	if err != nil {
		return nil, err
	}

	var (
		upsertPaths, deletePaths []string
		clauses                  []syncProtoClause
		pendingRecursive         bool
	)
loop:
	for {
		switch {
		case p.Token.Kind == token.TokenEOF:
			if pendingRecursive {
				return nil, errors.New("dangling RECURSIVE; expected UPSERT")
			}
			break loop
		case syncProtoTokenIs(p.Token, "RECURSIVE"):
			if pendingRecursive {
				return nil, errors.New("dangling RECURSIVE; expected UPSERT")
			}
			pendingRecursive = true
			if err := p.NextToken(); err != nil {
				return nil, err
			}
		case syncProtoTokenIs(p.Token, "UPSERT"):
			paths, err := parsePaths(p)
			if err != nil {
				return nil, fmt.Errorf("failed to parsePaths: %w", err)
			}
			clauses = append(clauses, syncProtoClause{recursive: pendingRecursive, paths: paths})
			upsertPaths = append(upsertPaths, paths...)
			pendingRecursive = false
		case syncProtoTokenIs(p.Token, "DELETE"):
			if pendingRecursive {
				return nil, errors.New("RECURSIVE DELETE is not supported")
			}
			paths, err := parsePaths(p)
			if err != nil {
				return nil, err
			}
			clauses = append(clauses, syncProtoClause{delete: true, paths: paths})
			deletePaths = append(deletePaths, paths...)
		default:
			if pendingRecursive {
				return nil, fmt.Errorf("dangling RECURSIVE; expected UPSERT, but: %q", syncProtoTokenText(p.Token))
			}
			return nil, fmt.Errorf("expected UPSERT or DELETE, but: %q", syncProtoTokenText(p.Token))
		}
	}
	upsertPaths = uniqFullNames(upsertPaths)
	deletePaths = uniqFullNames(deletePaths)
	if name, ok := firstSharedFullName(upsertPaths, deletePaths); ok {
		return nil, fmt.Errorf("SYNC PROTO BUNDLE conflict: %q appears in both UPSERT and DELETE", name)
	}
	return &SyncProtoStatement{UpsertPaths: upsertPaths, DeletePaths: deletePaths, clauses: clauses}, nil
}

// syncProtoTokenIs reports whether tok is word as a keyword or keyword-like ident.
// memefish lexes RECURSIVE as a reserved keyword (Kind == "RECURSIVE"), while
// UPSERT/DELETE remain identifiers.
func syncProtoTokenIs(tok token.Token, word string) bool {
	if tok.IsKeywordLike(word) {
		return true
	}
	return strings.EqualFold(string(tok.Kind), word)
}

func syncProtoTokenText(tok token.Token) string {
	if tok.Raw != "" {
		return tok.Raw
	}
	if tok.AsString != "" {
		return tok.AsString
	}
	return string(tok.Kind)
}

// parsePaths reads one parenthesized proto-name list after UPSERT or DELETE.
// memefish Parser.ParseExpr is a top-level parse and requires EOF after the
// expression, so a second clause would fail as leftover input. Isolate the
// next balanced "(...)" with the existing lexer (quoted names and comments may
// contain parentheses or operation words) and parse that substring.
func parsePaths(p *memefish.Parser) ([]string, error) {
	if err := p.NextToken(); err != nil {
		return nil, err
	}
	return parseParenthesizedProtoNames(p)
}

// parseParenthesizedProtoNames reads a balanced "(...)" proto-name list starting
// at the current token. After a successful parse the current token is the first
// token after the closing parenthesis.
func parseParenthesizedProtoNames(p *memefish.Parser) ([]string, error) {
	if p.Token.Kind != "(" {
		return nil, fmt.Errorf("expected path list, but: %q", p.Token.Raw)
	}

	start := p.Token.Pos
	depth := 0
	for {
		switch p.Token.Kind {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				src := p.Buffer[int(start):int(p.Token.End)]
				expr, err := parseMemefishExpr("", src)
				if err != nil {
					return nil, err
				}
				names, err := protoBundlePathsFromExpr(expr)
				if err != nil {
					return nil, err
				}
				if err := p.NextToken(); err != nil {
					return nil, err
				}
				return names, nil
			}
		case token.TokenEOF:
			return nil, fmt.Errorf("unterminated path list")
		}
		if err := p.NextToken(); err != nil {
			return nil, err
		}
	}
}

func protoBundlePathsFromExpr(expr ast.Expr) ([]string, error) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		name, err := exprToFullName(e.Expr)
		if err != nil {
			return nil, err
		}
		return sliceOf(name), nil
	case *ast.TupleStructLiteral:
		return lo.MapErr(e.Values, func(expr ast.Expr, _ int) (string, error) {
			return exprToFullName(expr)
		})
	default:
		return nil, fmt.Errorf("must be paren expr or tuple of path, but: %T", expr)
	}
}

func exprToFullName(expr ast.Expr) (string, error) {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name, nil
	case *ast.Path:
		return strings.Join(slices.Collect(loi.Map(slices.Values(e.Idents), func(ident *ast.Ident) string { return ident.Name })), "."), nil
	default:
		return "", fmt.Errorf("must be ident or path, but: %T", expr)
	}
}

func parseIsolationLevel(isolationLevel string) (sppb.TransactionOptions_IsolationLevel, error) {
	if isolationLevel == "" {
		return sppb.TransactionOptions_ISOLATION_LEVEL_UNSPECIFIED, nil
	}

	value := strings.Join(strings.Fields(strings.ToUpper(isolationLevel)), "_")

	p, ok := sppb.TransactionOptions_IsolationLevel_value[value]
	if !ok {
		return sppb.TransactionOptions_ISOLATION_LEVEL_UNSPECIFIED, fmt.Errorf("invalid isolation level: %q", value)
	}
	return sppb.TransactionOptions_IsolationLevel(p), nil
}

func parseExplainOptions(ss string) (map[string]*string, error) {
	m := make(map[string]*string)
	for s := range strings.FieldsSeq(ss) {
		before, after, found := strings.Cut(s, "=")
		if before == "" {
			return nil, fmt.Errorf("invalid EXPLAIN option, expect <key>[=<value>], but: %s", s)
		}
		m[strings.ToUpper(before)] = lo.Ternary(found, lo.ToPtr(after), nil)
	}
	return m, nil
}

func parseQueryFingerprint(command, s string) (int64, error) {
	fprint, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid fingerprint %q: expected %s <fingerprint> with an integer", strings.TrimSpace(s), command)
	}
	return fprint, nil
}
