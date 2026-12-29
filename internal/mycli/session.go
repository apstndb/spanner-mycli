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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	adminpb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	instancepb "cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"github.com/apstndb/adcplus"
	"github.com/apstndb/adcplus/tokensource"
	"github.com/apstndb/go-grpcinterceptors/selectlogging"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/structpb"

	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"google.golang.org/grpc"

	"cloud.google.com/go/spanner"
	instanceapi "cloud.google.com/go/spanner/admin/instance/apiv1"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"

	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors"
	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/logging"
	selector "github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/selector"
	"go.uber.org/zap"

	adminapi "cloud.google.com/go/spanner/admin/database/apiv1"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
)

var defaultClientConfig = spanner.ClientConfig{
	DisableNativeMetrics: true,
}

var defaultClientOpts = []option.ClientOption{
	option.WithGRPCConnectionPool(1),
}

func clientConfigForSystemVariables(sysVars *systemVariables) spanner.ClientConfig {
	if override := sysVars.Config.EmbeddedClientConfig; override != nil {
		return *override
	}
	return defaultClientConfig
}

// Use MEDIUM priority not to disturb regular workloads on the database.
const defaultPriority = sppb.RequestOptions_PRIORITY_MEDIUM

// getTimeoutForStatement returns the timeout applied at the statement execution
// boundary: ExecuteStatement wraps the context with this value exactly once, so
// individual operations must not layer their own timeouts on top. A user-set
// STATEMENT_TIMEOUT (nil until set) overrides the defaults: 10 minutes for
// ordinary statements, and 24 hours for partitioned DML to accommodate its
// long-running semantics. 24h is the CLI policy when no explicit timeout
// exists, not a server-required deadline.
func (s *Session) getTimeoutForStatement(stmt Statement) time.Duration {
	if s.systemVariables.Query.StatementTimeout != nil {
		return *s.systemVariables.Query.StatementTimeout
	}
	if s.usesPartitionedDMLTimeout(stmt) {
		return 24 * time.Hour
	}
	return 10 * time.Minute
}

// usesPartitionedDMLTimeout reports whether stmt would execute as partitioned
// DML, matching DmlStatement.Execute and bufferOrExecuteDML. Explicit
// PARTITIONED statements always use the PDML default; autocommit UPDATE/DELETE
// use it only on the executePDML route.
func (s *Session) usesPartitionedDMLTimeout(stmt Statement) bool {
	switch st := stmt.(type) {
	case *PartitionedDmlStatement:
		return true
	case *DmlStatement:
		if s.batch.IsActive() {
			return false
		}
		if s.systemVariables.Query.TryPartitionQuery {
			return false
		}
		switch mode := s.systemVariables.Query.QueryMode; {
		case mode != nil && *mode == sppb.ExecuteSqlRequest_PLAN:
			return false
		case mode != nil && *mode == sppb.ExecuteSqlRequest_PROFILE:
			return false
		}
		return autocommitUsesPartitionedDML(s, st.Dml)
	default:
		return false
	}
}

// Session represents a database session with transaction management.
type Session struct {
	mode         SessionMode
	client       *spanner.Client // can be nil in Detached mode
	adminClient  *adminapi.DatabaseAdminClient
	clientConfig spanner.ClientConfig
	clientOpts   []option.ClientOption
	// baseClientOpts is the immutable option slice passed into session
	// construction before insecure, gRPC logging, and defaultClientOpts are
	// appended. USE/DETACH must compose from this copy so those extras are not
	// re-appended onto the already-effective clientOpts.
	baseClientOpts  []option.ClientOption
	txn             *TransactionManager // transaction lifecycle + query execution
	systemVariables *systemVariables
	// connection is the construction identity (project, instance, database,
	// role). Client creation, Session.DatabasePath, and per-session
	// administrative resource paths use this copy, not the live registry
	// Connection on systemVariables.
	connection ConnectionVars

	// secureContext contains only CLI-set values. A successful connection
	// switch constructs a new Session, even when Database and Role match.
	secureContext map[string]*structpb.Value

	batch BatchManager

	// schemaGeneration is incremented after DDL execution to signal
	// that schema-dependent caches (e.g., fuzzy completion table list) are stale.
	schemaGeneration uint64

	// ddlCache caches the GetDatabaseDdl response to avoid redundant RPCs.
	// Invalidated on schemaGeneration change (DDL execution) and TTL expiry.
	ddlCache ddlCacheEntry

	// dumpDDLOverride replaces GetDatabaseDdlFresh in tests.
	dumpDDLOverride func(context.Context) (*adminpb.GetDatabaseDdlResponse, error)

	// dumpReadTxnProbe, if set, is invoked from the dump read-only callback
	// with the same transaction used for catalog preflight and first output.
	// Tests only; must not acquire the transaction mutex.
	dumpReadTxnProbe func(phase string, txn *spanner.ReadOnlyTransaction)

	// dumpCyclePreflightProbe, if set, is invoked for each table in a cyclic
	// safety SCC before the row-presence query. Tests only.
	dumpCyclePreflightProbe func(id tableID, txn *spanner.ReadOnlyTransaction) error

	// closed makes Close idempotent so runWithOutput cleanup can follow
	// handleExit / ExitOnError without double-closing clients.
	closed atomic.Bool

	// databaseExistsOverride replaces DatabaseExists in tests.
	databaseExistsOverride func(context.Context) (bool, error)

	// featureState is the keyed per-session store for feature state contributed
	// through the Feature seam (issue #778). Values implementing io.Closer are
	// closed at the end of Close in reverse creation order.
	featureState featureStore
}

// SchemaGeneration returns the current schema generation counter.
func (s *Session) SchemaGeneration() uint64 {
	return atomic.LoadUint64(&s.schemaGeneration)
}

// IncrementSchemaGeneration bumps the schema generation counter,
// signaling that schema-dependent caches should be invalidated.
func (s *Session) IncrementSchemaGeneration() {
	atomic.AddUint64(&s.schemaGeneration, 1)
}

// SessionHandler manages a session pointer and can handle session-changing statements
type SessionHandler struct {
	*Session

	// constructCandidate, if set, replaces createSessionWithIdentity for
	// USE/DETACH candidates. Tests inject it to observe live connection values
	// and callbacks without opening real clients.
	constructCandidate func(context.Context, ConnectionVars) (*Session, error)
}

func NewSessionHandler(session *Session) *SessionHandler {
	return &SessionHandler{Session: session}
}

func (h *SessionHandler) GetSession() *Session {
	return h.Session
}

func (h *SessionHandler) Close() {
	if h.Session != nil {
		h.Session.Close()
	}
}

// ExecuteStatement executes a statement, handling session-changing statements appropriately
func (h *SessionHandler) ExecuteStatement(ctx context.Context, stmt Statement) (*Result, error) {
	// Handle session-changing statements
	switch s := stmt.(type) {
	case *UseStatement:
		if h.txn != nil {
			_ = h.txn.consumeIdleNotice(true)
			_ = h.txn.consumeTransactionTimeoutNotice(s)
		}
		return h.handleUse(ctx, s)
	case *UseDatabaseMetaCommand:
		if h.txn != nil {
			_ = h.txn.consumeIdleNotice(true)
			_ = h.txn.consumeTransactionTimeoutNotice(s)
		}
		// Convert UseDatabaseMetaCommand to UseStatement and handle it
		useStmt := &UseStatement{
			Database: s.Database,
			Role:     "", // \u command doesn't support ROLE parameter
		}
		return h.handleUse(ctx, useStmt)
	case *DetachStatement:
		if h.txn != nil {
			_ = h.txn.consumeIdleNotice(true)
			_ = h.txn.consumeTransactionTimeoutNotice(s)
		}
		return h.handleDetach(ctx, s)
	default:
		// For regular statements, delegate to the embedded session
		return h.Session.ExecuteStatement(ctx, stmt)
	}
}

// createCandidateSession builds a replacement Session for identity while
// sharing the live systemVariables. Constructor internals do not bind
// inTransaction / TRANSACTION_TAG / inManualBatch callbacks; adoptSession
// publishes them.
func (h *SessionHandler) createCandidateSession(ctx context.Context, identity ConnectionVars) (*Session, error) {
	if h.constructCandidate != nil {
		return h.constructCandidate(ctx, identity)
	}

	return createSessionWithIdentity(ctx, h.systemVariables, identity, h.candidateClientOpts()...)
}

// candidateClientOpts returns the immutable pre-composition client options for
// a USE/DETACH replacement session. Composing from the effective clientOpts
// would re-append insecure, logging, and default options on every switch.
func (h *SessionHandler) candidateClientOpts() []option.ClientOption {
	if current := h.Session; current != nil {
		return slices.Clone(current.baseClientOpts)
	}
	return nil
}

// validateSessionSwitch rejects USE/DETACH while a transaction or batch is
// active. Switching sessions would silently abandon the transaction (its locks
// would persist until client teardown) and drop any buffered batch statements.
func (h *SessionHandler) validateSessionSwitch() error {
	if h.Session == nil {
		return nil
	}
	if h.txn.InTransaction() {
		return errors.New("cannot switch session while a transaction is active; COMMIT, ROLLBACK, or CLOSE it first")
	}
	if h.batch.IsActive() || (h.txn != nil && h.txn.HasAutomaticDML()) {
		return errors.New("cannot switch session while a batch is active; RUN BATCH or ABORT BATCH first")
	}
	return nil
}

// adoptSession retires the current session and publishes candidate as the live
// session. Live Database/Role and the live session callbacks (inTransaction,
// TRANSACTION_TAG, inManualBatch) are assigned together after the old session
// is closed. No validation or client creation happens here. Callback presence
// is preserved (including DETACH): init-only policy treats a non-nil
// inTransaction as "session initialized".
func (h *SessionHandler) adoptSession(candidate *Session) {
	old := h.Session
	if old != nil {
		old.Close()
	}
	sv := candidate.systemVariables
	h.Session = candidate
	sv.Connection.Database = candidate.connection.Database
	sv.Connection.Role = candidate.connection.Role
	bindLiveSessionCallbacks(sv, candidate)
}

// switchSession constructs and validates a replacement session for database/role
// without mutating live connection values or callbacks. On failure only the
// candidate is closed. On success adoptSession publishes the candidate.
func (h *SessionHandler) switchSession(ctx context.Context, database, role string, validate func(*Session) error) (*Result, error) {
	if err := h.validateSessionSwitch(); err != nil {
		return nil, err
	}

	identity := h.systemVariables.Connection
	identity.Database = database
	identity.Role = role

	candidate, err := h.createCandidateSession(ctx, identity)
	if err != nil {
		return nil, err
	}

	if validate != nil {
		if err := validate(candidate); err != nil {
			candidate.Close()
			return nil, err
		}
	}

	h.adoptSession(candidate)
	return &Result{}, nil
}

func (h *SessionHandler) handleUse(ctx context.Context, s *UseStatement) (*Result, error) {
	return h.switchSession(ctx, s.Database, s.Role, func(newSession *Session) error {
		exists, err := newSession.DatabaseExists(ctx)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("unknown database %q", s.Database)
		}
		return nil
	})
}

func (h *SessionHandler) handleDetach(ctx context.Context, s *DetachStatement) (*Result, error) {
	// Clear database and role to switch to detached mode
	return h.switchSession(ctx, "", "", nil)
}

type SessionMode int

const (
	Detached SessionMode = iota
	DatabaseConnected
)

var (
	_ transaction = (*spanner.ReadOnlyTransaction)(nil)
	_ transaction = (*spanner.ReadWriteTransaction)(nil)
)

func logGrpcClientOptions() []option.ClientOption {
	zapDevelopmentConfig := zap.NewDevelopmentConfig()
	zapDevelopmentConfig.DisableCaller = true
	zapLogger, _ := zapDevelopmentConfig.Build(zap.Fields())

	return []option.ClientOption{
		option.WithGRPCDialOption(grpc.WithChainUnaryInterceptor(
			selector.UnaryClientInterceptor(
				logging.UnaryClientInterceptor(InterceptorLogger(zapLogger),
					logging.WithLogOnEvents(logging.FinishCall, logging.PayloadSent, logging.PayloadReceived)),
				selector.MatchFunc(func(ctx context.Context, callMeta interceptors.CallMeta) bool {
					return true
				})))),
		option.WithGRPCDialOption(grpc.WithChainStreamInterceptor(
			selectlogging.StreamClientInterceptor(InterceptorLogger(zapLogger), selector.MatchFunc(func(ctx context.Context, callMeta interceptors.CallMeta) bool {
				req, ok := callMeta.ReqOrNil.(*sppb.ExecuteSqlRequest)
				return !ok || req.GetRequestOptions().GetRequestTag() != "spanner_mycli_heartbeat"
			}), selectlogging.WithLogOnEvents(selectlogging.FinishCall, selectlogging.PayloadSent, selectlogging.PayloadReceived)),
		)),
	}
}

func NewSession(ctx context.Context, sysVars *systemVariables, opts ...option.ClientOption) (*Session, error) {
	session, err := newSessionWithIdentity(ctx, sysVars, sysVars.Connection, opts...)
	if err != nil {
		return nil, err
	}
	bindLiveSessionCallbacks(sysVars, session)
	return session, nil
}

// createSessionWithIdentity constructs a Session for identity while sharing
// sysVars for registry, query/transaction settings, runtime logging,
// StreamManager and feature variables. It does not bind inTransaction,
// transactionTagView, transactionTagSlot, setTransactionTagSlot, transactionTagWritable, or inManualBatch; public
// constructors and SessionHandler.adoptSession publish those callbacks after
// the session is fully constructed and validated.
func createSessionWithIdentity(ctx context.Context, sysVars *systemVariables, identity ConnectionVars, opts ...option.ClientOption) (*Session, error) {
	if identity.Database == "" {
		return newAdminSessionWithIdentity(ctx, sysVars, identity, opts...)
	}
	return newSessionWithIdentity(ctx, sysVars, identity, opts...)
}

func newSessionWithIdentity(ctx context.Context, sysVars *systemVariables, identity ConnectionVars, opts ...option.ClientOption) (*Session, error) {
	return newSessionWithFactories(
		ctx,
		sysVars,
		identity,
		spanner.NewClientWithConfig,
		adminapi.NewDatabaseAdminClient,
		func(client *spanner.Client) { client.Close() },
		opts...,
	)
}

func clientConfigForIdentity(sysVars *systemVariables, identity ConnectionVars) spanner.ClientConfig {
	clientConfig := clientConfigForSystemVariables(sysVars)
	clientConfig.DatabaseRole = identity.Role
	forceNilDirectedReadOnCopiedClientConfig(&clientConfig)
	overlayClientMetricsProvider(&clientConfig, sysVars)
	overlayEndToEndTracing(&clientConfig, sysVars)
	return clientConfig
}

func appendSessionClientOptions(sysVars *systemVariables, opts []option.ClientOption) []option.ClientOption {
	out := slices.Clone(opts)
	if sysVars.Config.Insecure && len(sysVars.Config.EmbeddedClientOptions) == 0 {
		out = append(out, option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	}
	if sysVars.Config.LogGrpc {
		out = append(out, logGrpcClientOptions()...)
	}
	return append(out, defaultClientOpts...)
}

func newConstructedSession(
	mode SessionMode,
	client *spanner.Client,
	adminClient *adminapi.DatabaseAdminClient,
	clientConfig spanner.ClientConfig,
	opts []option.ClientOption,
	sysVars *systemVariables,
	identity ConnectionVars,
) *Session {
	s := &Session{
		mode:            mode,
		client:          client,
		clientConfig:    clientConfig,
		clientOpts:      opts,
		adminClient:     adminClient,
		txn:             newTransactionManager(client, sysVars, clientConfig),
		systemVariables: sysVars,
		connection:      identity,
	}
	return s
}

func finishConstructedSession(s *Session, baseOpts []option.ClientOption) *Session {
	s.baseClientOpts = slices.Clone(baseOpts)
	return s
}

func newSessionWithFactories(
	ctx context.Context,
	sysVars *systemVariables,
	identity ConnectionVars,
	clientFactory func(context.Context, string, spanner.ClientConfig, ...option.ClientOption) (*spanner.Client, error),
	adminClientFactory func(context.Context, ...option.ClientOption) (*adminapi.DatabaseAdminClient, error),
	closeClient func(*spanner.Client),
	opts ...option.ClientOption,
) (*Session, error) {
	clientConfig := clientConfigForIdentity(sysVars, identity)
	baseOpts := slices.Clone(opts)
	opts = appendSessionClientOptions(sysVars, baseOpts)
	client, err := clientFactory(ctx, identity.DatabasePath(), clientConfig, opts...)
	if err != nil {
		return nil, err
	}

	adminClient, err := adminClientFactory(ctx, opts...)
	if err != nil {
		closeClient(client)
		return nil, err
	}

	return finishConstructedSession(newConstructedSession(DatabaseConnected, client, adminClient, clientConfig, opts, sysVars, identity), baseOpts), nil
}

func NewAdminSession(ctx context.Context, sysVars *systemVariables, opts ...option.ClientOption) (*Session, error) {
	session, err := newAdminSessionWithIdentity(ctx, sysVars, sysVars.Connection, opts...)
	if err != nil {
		return nil, err
	}
	bindLiveSessionCallbacks(sysVars, session)
	return session, nil
}

func newAdminSessionWithIdentity(ctx context.Context, sysVars *systemVariables, identity ConnectionVars, opts ...option.ClientOption) (*Session, error) {
	session, err := newAdminSessionWithFactories(ctx, sysVars, identity, adminapi.NewDatabaseAdminClient, opts...)
	if err != nil {
		return nil, err
	}

	exists, err := session.InstanceExists(ctx)
	if err != nil {
		session.Close()
		return nil, err
	}
	if !exists {
		session.Close()
		return nil, fmt.Errorf("unknown instance %q", identity.Instance)
	}

	return session, nil
}

func newAdminSessionWithFactories(
	ctx context.Context,
	sysVars *systemVariables,
	identity ConnectionVars,
	adminClientFactory func(context.Context, ...option.ClientOption) (*adminapi.DatabaseAdminClient, error),
	opts ...option.ClientOption,
) (*Session, error) {
	clientConfig := clientConfigForIdentity(sysVars, identity)
	baseOpts := slices.Clone(opts)
	opts = appendSessionClientOptions(sysVars, baseOpts)
	adminClient, err := adminClientFactory(ctx, opts...)
	if err != nil {
		return nil, err
	}

	return finishConstructedSession(newConstructedSession(Detached, nil, adminClient, clientConfig, opts, sysVars, identity), baseOpts), nil
}

func (s *Session) Mode() SessionMode {
	return s.mode
}

func (s *Session) IsDetached() bool {
	return s.mode == Detached
}

func (s *Session) RequiresDatabaseConnection() bool {
	return s.client == nil
}

func (s *Session) ValidateDetachedOperation() error {
	// Detached operations only require adminClient, which is always present
	return nil
}

func (s *Session) ValidateDatabaseOperation() error {
	if s.client == nil {
		return errors.New("database operation requires a database connection")
	}
	return nil
}

func (s *Session) ValidateStatementExecution(stmt Statement) error {
	if s.IsDetached() {
		// In Detached mode, only DetachedCompatible statements can be executed
		if _, ok := stmt.(DetachedCompatible); !ok {
			return errors.New("no database selected; use USE <database>; to connect, or SHOW DATABASES; to list databases")
		}
	}
	// In DatabaseConnected mode, all statements can be executed
	return nil
}

// ddlCacheEntry stores a cached GetDatabaseDdl response.
type ddlCacheEntry struct {
	mu               sync.Mutex
	response         *adminpb.GetDatabaseDdlResponse
	fetchedAt        time.Time
	schemaGeneration uint64
	nowFunc          func() time.Time // for testing; defaults to time.Now
}

// now returns the current time, using nowFunc if set or time.Now otherwise.
func (c *ddlCacheEntry) now() time.Time {
	if c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

const ddlCacheTTL = 30 * time.Second

// GetDatabaseDdlFresh fetches schema DDL without using the 30-second cache.
// DUMP data-catalog interleave edges use this so a stale cached parent FQN
// cannot silently bind the wrong schema. It does not populate ddlCache.
func (s *Session) GetDatabaseDdlFresh(ctx context.Context) (*adminpb.GetDatabaseDdlResponse, error) {
	if s.dumpDDLOverride != nil {
		return s.dumpDDLOverride(ctx)
	}
	return s.adminClient.GetDatabaseDdl(ctx, &adminpb.GetDatabaseDdlRequest{
		Database: s.DatabasePath(),
	})
}

// GetDatabaseDdlCached returns the cached DDL response, fetching from the API
// only when the cache is stale (TTL expired or schema generation changed).
func (s *Session) GetDatabaseDdlCached(ctx context.Context) (*adminpb.GetDatabaseDdlResponse, error) {
	s.ddlCache.mu.Lock()
	defer s.ddlCache.mu.Unlock()

	gen := s.SchemaGeneration()

	now := s.ddlCache.now()
	if s.ddlCache.response != nil &&
		s.ddlCache.schemaGeneration == gen &&
		now.Sub(s.ddlCache.fetchedAt) < ddlCacheTTL {
		return s.ddlCache.response, nil
	}

	resp, err := s.adminClient.GetDatabaseDdl(ctx, &adminpb.GetDatabaseDdlRequest{
		Database: s.DatabasePath(),
	})
	if err != nil {
		return nil, err
	}

	s.ddlCache.response = resp
	s.ddlCache.fetchedAt = now
	s.ddlCache.schemaGeneration = gen
	return resp, nil
}

// The GEMINI doc cache moved to internal/mycli/feature/llm (#778): it now lives
// in the per-Session feature store (mycli.FeatureState, key "llm.doccache") and
// is closed via the io.Closer contract at the end of Session.Close.

func (s *Session) GetDatabaseSchema(ctx context.Context) ([]string, *descriptorpb.FileDescriptorSet, error) {
	resp, err := s.GetDatabaseDdlCached(ctx)
	if err != nil {
		return nil, nil, err
	}

	var fds descriptorpb.FileDescriptorSet
	err = proto.Unmarshal(resp.GetProtoDescriptors(), &fds)
	if err != nil {
		return nil, nil, err
	}

	return resp.GetStatements(), &fds, nil
}

func (s *Session) Close() {
	if s == nil || !s.closed.CompareAndSwap(false, true) {
		return
	}

	// Close any active transaction context (which stops heartbeat)
	if s.txn != nil {
		s.txn.clearTransactionContext()
		s.txn.restoreLocalVarsIfIdle()
	}

	if s.client != nil {
		s.client.Close()
		s.client = nil
	}
	s.secureContext = nil
	if s.adminClient != nil {
		err := s.adminClient.Close()
		if err != nil {
			slog.Error("error on adminClient.Close()", "err", err)
		}
		s.adminClient = nil
	}

	// Feature-seam state closes last (after the core clients above), in reverse
	// creation order. This includes the GEMINI doc cache (#778).
	s.featureState.closeAll()

	// No need to close tee file here as it's managed by StreamManager
}

func (s *Session) DatabasePath() string {
	return s.connection.DatabasePath()
}

func (s *Session) InstancePath() string {
	return s.connection.InstancePath()
}

// InstanceExists reports whether the configured Spanner instance is reachable.
// The caller's ctx is honored (including cancellation); a 30s timeout is layered
// on top as an upper bound so a hung RPC cannot block indefinitely.
func (s *Session) InstanceExists(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second*30)
	defer cancel()

	// Method 1: Try listing databases (databases.list) first
	// This works for users with database-level permissions and uses the already available adminClient
	dbIter := s.adminClient.ListDatabases(ctx, &adminpb.ListDatabasesRequest{
		Parent:   s.InstancePath(),
		PageSize: 1, // Only check if instance is accessible
	})

	// Try to get the first item from iterator
	_, listErr := dbIter.Next()

	if listErr == nil {
		// Successfully got at least one database, instance exists
		return true, nil
	}

	// Check if it's an iterator.Done error (no databases but instance exists)
	if listErr == iterator.Done {
		return true, nil
	}

	// If the failure is caused by context cancellation or deadline (either the
	// caller's ctx or the layered 30s bound), short-circuit and return that
	// error directly. Method 2 would only issue another RPC on the same dead
	// ctx and mislabel a cancellation as "checking instance existence failed".
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	if status.Code(listErr) == codes.Canceled || status.Code(listErr) == codes.DeadlineExceeded {
		return false, listErr
	}

	switch status.Code(listErr) {
	case codes.NotFound:
		return false, nil
	case codes.PermissionDenied:
		// Fall through to try instance admin API
	default:
		// For other errors, fall through to try instance admin API
	}

	// Method 2: Try using instance admin API (instances.get)
	// This works for users with spanner.instances.get permission (like Database Reader role)
	instanceAdminClient, err := instanceapi.NewInstanceAdminClient(ctx, s.clientOpts...)
	if err != nil {
		// instances.get was never attempted here because the admin client could
		// not be created. Surface both the original databases.list error (listErr)
		// and the client-creation error via errors.Join so the message reflects
		// reality (do not claim instances.get was tried).
		return false, fmt.Errorf("checking instance existence failed: spanner.databases.list failed and the instance admin client could not be created: %w", errors.Join(listErr, err))
	}
	defer func() {
		if closeErr := instanceAdminClient.Close(); closeErr != nil {
			slog.Error("error on instanceAdminClient.Close()", "err", closeErr)
		}
	}()

	_, err = instanceAdminClient.GetInstance(ctx, &instancepb.GetInstanceRequest{
		Name: s.InstancePath(),
	})

	if err == nil {
		return true, nil
	}

	switch status.Code(err) {
	case codes.NotFound:
		return false, nil
	case codes.PermissionDenied:
		// Both methods failed with permission denied
		// The instance likely exists but we don't have sufficient permissions
		// to verify its existence. Return an error to inform the user.
		return false, fmt.Errorf("insufficient permissions to verify instance existence: tried both spanner.databases.list and spanner.instances.get")
	default:
		// Wrap with %w to preserve the gRPC status so downstream printError can
		// still extract the status code and details instead of a flattened string.
		return false, fmt.Errorf("checking instance existence failed: %w", err)
	}
}

func (s *Session) DatabaseExists(ctx context.Context) (bool, error) {
	if s.databaseExistsOverride != nil {
		return s.databaseExistsOverride(ctx)
	}

	if err := s.ValidateDatabaseOperation(); err != nil {
		return false, err
	}

	// For users who don't have `spanner.databases.get` IAM permission,
	// check database existence by running an actual query.
	// cf. https://github.com/cloudspannerecosystem/spanner-cli/issues/10
	ctx, cancel := context.WithTimeout(ctx, time.Second*5)
	defer cancel()
	stmt := spanner.NewStatement("SELECT 1")
	iter := s.client.Single().
		QueryWithOptions(ctx, stmt, spanner.QueryOptions{
			Priority:            s.txn.currentPriorityWithLock(),
			DirectedReadOptions: s.systemVariables.Query.DirectedRead,
		})
	defer iter.Stop()

	_, err := iter.Next()
	if err == nil {
		return true, nil
	}
	switch spanner.ErrCode(err) {
	case codes.NotFound:
		return false, nil
	case codes.InvalidArgument:
		return false, nil
	default:
		// Wrap with %w to preserve the gRPC status for downstream printError.
		return false, fmt.Errorf("checking database existence failed: %w", err)
	}
}

// RecreateClient closes the current client and creates a new client for the session.
// The caller's ctx governs client creation so cancellation is respected.
func (s *Session) RecreateClient(ctx context.Context) error {
	return s.replaceDataClient(ctx, s.secureContext)
}

func (s *Session) replaceDataClient(ctx context.Context, values map[string]*structpb.Value) error {
	if err := s.ValidateDatabaseOperation(); err != nil {
		return err
	}

	cfg := s.clientConfig
	forceNilDirectedReadOnCopiedClientConfig(&cfg)
	s.clientConfig.DirectedReadOptions = nil
	cfg.ClientContext = withSecureContext(cfg.ClientContext, values)
	c, err := spanner.NewClientWithConfig(ctx, s.DatabasePath(), cfg, s.clientOpts...)
	if err != nil {
		return err
	}
	// Refuse the swap if a transaction context is still live: SetClient enforces
	// the lifecycle invariant that the old client must not be closed while a
	// transaction (and its heartbeat goroutine) could still use it. Recoverable
	// SAVEPOINT abort skips RecreateClient while that owner is attached. On
	// refusal, close the NEW client and surface the error (it joins the Aborted
	// error at the caller). Only on success close the OLD client and update
	// Session.client.
	if err := s.txn.SetClient(c); err != nil {
		c.Close()
		return err
	}
	s.client.Close()
	s.client = c
	s.secureContext = values
	return nil
}

func parseDirectedReadOption(directedReadOptionText string) (*sppb.DirectedReadOptions, error) {
	if trimmed := strings.TrimSpace(directedReadOptionText); strings.HasPrefix(trimmed, "{") {
		return parseDirectedReadJSON(trimmed)
	}

	directedReadOption := strings.Split(directedReadOptionText, ":")
	if len(directedReadOption) > 2 {
		return nil, fmt.Errorf("directed read option must be in the form of <replica_location>:<replica_type>, but got %q", directedReadOptionText)
	}

	replicaSelection := sppb.DirectedReadOptions_ReplicaSelection{
		Location: directedReadOption[0],
	}

	if len(directedReadOption) == 2 {
		switch strings.ToUpper(directedReadOption[1]) {
		case "READ_ONLY":
			replicaSelection.Type = sppb.DirectedReadOptions_ReplicaSelection_READ_ONLY
		case "READ_WRITE":
			replicaSelection.Type = sppb.DirectedReadOptions_ReplicaSelection_READ_WRITE
		default:
			return nil, fmt.Errorf("<replica_type> must be either READ_WRITE or READ_ONLY, but got %q", directedReadOption[1])
		}
	}

	return &sppb.DirectedReadOptions{
		Replicas: &sppb.DirectedReadOptions_IncludeReplicas_{
			IncludeReplicas: &sppb.DirectedReadOptions_IncludeReplicas{
				ReplicaSelections:    []*sppb.DirectedReadOptions_ReplicaSelection{&replicaSelection},
				AutoFailoverDisabled: true,
			},
		},
	}, nil
}

func (s *Session) pendingBatchInfo() *BatchInfo {
	if info := s.batch.Info(); info != nil {
		return info
	}
	if s.txn != nil {
		return s.txn.AutomaticBatchInfo()
	}
	return nil
}

var errReadOnly = errors.New("can't execute this statement in READONLY mode")

func (s *Session) failStatementIfReadOnly() error {
	if s.systemVariables.Transaction.ReadOnly {
		return errReadOnly
	}

	return nil
}

// ExecuteStatement executes stmt with the session's default output destination
// (StreamManager writer, or nil so streaming paths buffer). Nested execution
// that must keep a caller-provided destination should use
// ExecuteStatementWithOutput instead.
// If stmt is a MutationStatement, pending transaction is determined and fails if there is an active read-only transaction.
func (s *Session) ExecuteStatement(ctx context.Context, stmt Statement) (*Result, error) {
	return s.ExecuteStatementWithOutput(ctx, stmt, OperationOutput{})
}

func (s *Session) executeStatement(ctx context.Context, stmt Statement, out OperationOutput) (result *Result, err error) {
	// Owner-aware deferred retirement: enter the statement frame so a
	// timeout callback can only mark expirePending, then drain any
	// already-detached undo, run the test seam, and apply the barrier
	// before statement-timeout defaults are read. Timer goroutines never
	// call Registry.Set. Nested ExecuteStatement increments depth.
	if s.txn != nil {
		s.txn.enterStatement()
		defer s.txn.leaveStatement()
		s.txn.restoreLocalVarsIfIdle()
		if s.txn.afterEntryRestore != nil {
			s.txn.afterEntryRestore()
		}
		s.txn.syncExpiredOwnerRestore()
		if err := s.txn.consumeIdleNotice(acksIdleNotice(stmt)); err != nil {
			return nil, err
		}
		if err := s.txn.consumeTransactionTimeoutNotice(stmt); err != nil {
			return nil, err
		}
	}

	// Validate statement compatibility with current session mode
	if err := s.ValidateStatementExecution(stmt); err != nil {
		return nil, err
	}

	if s.txn != nil {
		if _, ok := stmt.(savepointRecoverySafeStatement); !ok {
			if err := s.txn.rejectIfRecovering(); err != nil {
				return nil, err
			}
		}
	}

	// Apply statement timeout based on statement type
	timeout := s.getTimeoutForStatement(stmt)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := s.ensureLazyAutocommitOwner(ctx, stmt); err != nil {
		return nil, err
	}

	defer func() {
		if result != nil {
			result.BatchInfo = s.pendingBatchInfo()
		}
	}()
	// SET LOCAL values revert when the transaction ends for any reason:
	// COMMIT/ROLLBACK/CLOSE statements, or automatic rollback on statement error.
	// All those paths funnel through here, so one post-statement check suffices.
	defer func() {
		if s.txn != nil {
			s.txn.restoreLocalVarsIfIdle()
		}
	}()
	if _, ok := stmt.(MutationStatement); ok {
		result := &Result{}
		if err := s.failStatementIfReadOnly(); err != nil {
			return result, err
		}
		if _, err := s.txn.DetermineTransaction(ctx); err != nil {
			return result, err
		}
		return stmt.Execute(ctx, s, out)
	}

	if _, ok := stmt.(nonTransactionalMutationStatement); ok {
		if err := s.failStatementIfReadOnly(); err != nil {
			return &Result{}, err
		}
	}

	// Conditionally mutating statements (e.g. mutating CQL) participate in the
	// READONLY guard but do not determine a pending Spanner transaction, since
	// they do not use the Spanner transaction machinery.
	if cm, ok := stmt.(ConditionallyMutatingStatement); ok && cm.isConditionallyMutating() {
		if err := s.failStatementIfReadOnly(); err != nil {
			return &Result{}, err
		}
	}

	return stmt.Execute(ctx, s, out)
}

// createAuthClientOptions builds credential-related client options.
// When allowWithoutAuthentication is false, Spanner emulator auth
// (WithoutAuthentication) is skipped so non-Spanner clients (e.g. BigQuery) use
// real credentials instead.
func createAuthClientOptions(ctx context.Context, credential []byte, sysVars *systemVariables, allowWithoutAuthentication bool) ([]option.ClientOption, error) {
	switch {
	case allowWithoutAuthentication && sysVars.Config.WithoutAuthentication:
		return []option.ClientOption{option.WithoutAuthentication()}, nil
	case sysVars.Config.EnableADCPlus:
		source, err := tokensource.SmartAccessTokenSource(ctx, adcplus.WithCredentialsJSON(credential), adcplus.WithTargetPrincipal(sysVars.Config.ImpersonateServiceAccount))
		if err != nil {
			return nil, err
		}
		return []option.ClientOption{option.WithTokenSource(source)}, nil
	case len(credential) > 0:
		opt, err := credentialsJSONOption(credential)
		if err != nil {
			return nil, err
		}
		return []option.ClientOption{opt}, nil
	default:
		return nil, nil
	}
}

// createClientOptions creates client options based on credential and system variables
func createClientOptions(ctx context.Context, credential []byte, sysVars *systemVariables) ([]option.ClientOption, error) {
	if len(sysVars.Config.EmbeddedClientOptions) > 0 {
		return append([]option.ClientOption(nil), sysVars.Config.EmbeddedClientOptions...), nil
	}

	var opts []option.ClientOption
	if sysVars.Config.Host != "" && sysVars.Config.Port != 0 {
		// Reconstruct the endpoint, adding brackets back for IPv6 addresses
		endpoint := net.JoinHostPort(sysVars.Config.Host, strconv.Itoa(sysVars.Config.Port))
		opts = append(opts, option.WithEndpoint(endpoint))
	}

	if len(sysVars.Config.TLSClientOptions) > 0 {
		opts = append(opts, sysVars.Config.TLSClientOptions...)
	}

	authOpts, err := createAuthClientOptions(ctx, credential, sysVars, true)
	if err != nil {
		return nil, err
	}
	return append(opts, authOpts...), nil
}

func credentialsJSONOption(credential []byte) (option.ClientOption, error) {
	var metadata struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(credential, &metadata); err != nil {
		return nil, fmt.Errorf("parse credential type: %w", err)
	}
	if metadata.Type == "" {
		return nil, errors.New("credential JSON missing type")
	}

	switch metadata.Type {
	case string(option.ServiceAccount):
		return option.WithAuthCredentialsJSON(option.ServiceAccount, credential), nil
	case string(option.AuthorizedUser):
		return option.WithAuthCredentialsJSON(option.AuthorizedUser, credential), nil
	case string(option.ImpersonatedServiceAccount):
		return option.WithAuthCredentialsJSON(option.ImpersonatedServiceAccount, credential), nil
	case string(option.ExternalAccount):
		return option.WithAuthCredentialsJSON(option.ExternalAccount, credential), nil
	default:
		return nil, fmt.Errorf("unsupported credential type %q", metadata.Type)
	}
}

func createSession(ctx context.Context, credential []byte, sysVars *systemVariables) (*Session, error) {
	opts, err := createClientOptions(ctx, credential, sysVars)
	if err != nil {
		return nil, err
	}
	session, err := createSessionWithIdentity(ctx, sysVars, sysVars.Connection, opts...)
	if err != nil {
		return nil, err
	}
	bindLiveSessionCallbacks(sysVars, session)
	return session, nil
}
