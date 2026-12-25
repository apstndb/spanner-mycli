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
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"cloud.google.com/go/spanner"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"github.com/samber/lo"
)

// Transaction state errors
var (
	ErrNoTransaction             = errors.New("no active transaction")
	ErrNotInReadWriteTransaction = errors.New("not in read-write transaction")
	ErrNotInReadOnlyTransaction  = errors.New("not in read-only transaction")
	ErrNotInPendingTransaction   = errors.New("not in pending transaction")
	errHeartbeatOwnerReplaced    = errors.New("heartbeat owner replaced")
)

// newStoppedIterator creates a stopped RowIterator.
// When a stopped iterator is used (via Next() or Do()), it immediately returns iterator.Done.
// This is the idiomatic way in the Google Cloud Spanner library to handle cases where
// we need to return a non-nil iterator that indicates no results.
//
// Note: We cannot return custom errors through a stopped iterator. The caller will need
// to check for other indicators (like nil transaction) to understand why the query failed.
func newStoppedIterator() *spanner.RowIterator {
	iter := &spanner.RowIterator{}
	iter.Stop()
	return iter
}

// QueryResult holds the result of a query operation with optional transaction.
type QueryResult struct {
	Iterator    *spanner.RowIterator
	Transaction *spanner.ReadOnlyTransaction
}

// UpdateResult holds the complete result of an update operation.
type UpdateResult struct {
	// Rows holds the raw typed rows returned by the operation (e.g., THEN
	// RETURN); display formatting is deferred to display time (issue #738 PR2).
	Rows     []*spanner.Row
	Stats    map[string]any          // Query statistics from the operation
	Count    int64                   // Number of rows affected by the update
	Metadata *sppb.ResultSetMetadata // Metadata about the result set
	Plan     *sppb.QueryPlan         // Query execution plan (when requested)
	capture  *captureToken           // journal identity for buffered display completion
}

// DMLResult holds the results of a DML operation execution including commit information.
type DMLResult struct {
	Affected       int64                   // Total number of rows affected by the DML operation
	CommitResponse spanner.CommitResponse  // Commit response including timestamp and stats
	Plan           *sppb.QueryPlan         // Query execution plan (when requested)
	Metadata       *sppb.ResultSetMetadata // Metadata about the result set
}

// TransactionManager manages transaction lifecycle, query execution,
// and mutex-based concurrency for transaction state.
//
// Mutex Protection Rationale:
//
// While spanner-mycli is primarily a CLI tool with sequential user interactions,
// mutex protection is essential for several reasons:
//
// 1. **Goroutine safety**: Even in a CLI, operations may spawn goroutines:
//   - Background heartbeat for long-running transactions
//   - Progress bars and monitoring features
//   - Future parallel query execution features
//   - Signal handlers (Ctrl+C) that may access transaction state
//
// 2. **Correctness over performance**: The mutex ensures:
//   - Atomic check-and-act operations (e.g., checking transaction state before modifying)
//   - Prevention of use-after-free bugs if transaction is closed concurrently
//   - Consistent transaction state across all operations
//
// 3. **Future extensibility**: The mutex-based design allows for:
//   - Safe addition of concurrent features without major refactoring
//   - Integration with tools that may access session state concurrently
//   - Support for multiplexed connections or parallel operations
//
// 4. **Best practices**: Following Go's concurrency principles:
//   - "Don't communicate by sharing memory; share memory by communicating"
//   - When sharing is necessary (as with session state), protect it properly
//   - Make the zero value useful - mutex provides safe default behavior
//
// The performance overhead of mutex operations is negligible for CLI usage patterns,
// while the safety guarantees prevent subtle bugs that could corrupt user data.
type TransactionManager struct {
	tc *transactionContext
	// mu protects the transaction context (tc) from concurrent access.
	// Using RWMutex allows multiple concurrent reads while maintaining exclusive writes.
	// Direct access to tc is managed through withTransactionContextWithLock base method.
	// Helper functions that work with transaction context:
	// - withTransactionContextWithLock: Base method for all tc manipulation (acquires write lock)
	// - withReadWriteTransaction, withReadWriteTransactionContext, withReadOnlyTransaction: Type-safe transaction access
	// - clearTransactionContext, TransactionAttrsWithLock: Safe context management
	// All transaction context access MUST go through these helpers.
	//
	// Naming convention: methods with a WithLock suffix acquire mu internally;
	// methods with a Locked suffix assume the caller already holds mu. Go
	// mutexes are not reentrant, so calling a WithLock method from a callback
	// that already runs under mu (e.g. inside withTransactionLocked) deadlocks;
	// use the Locked variant there instead.
	mu           sync.RWMutex
	client       *spanner.Client      // same pointer as Session.client
	sysVars      *systemVariables     // same pointer as Session.systemVariables
	clientConfig spanner.ClientConfig // for directed read in tryQueryInTransaction

	// pendingLocalVarRestore holds SET LOCAL undo detached from a retired
	// transactionContext under tm.mu. Registry.Set replay happens only after
	// unlocking, at Session.ExecuteStatement / Session.Close. Direct manager
	// calls do not acquire a new automatic restoration contract.
	pendingLocalVarRestore []savedLocalVar

	// Test seams. Production remains nil.
	// queryAfterCollectHook runs after the ordinary collector or PROFILE
	// iterator consumer returns, so injected errors share those error branches.
	// commitOverride substitutes CommitWithReturnResp; cleanup after the
	// attempt is unchanged.
	queryAfterCollectHook func() error
	commitOverride        func(context.Context, *spanner.ReadWriteStmtBasedTransaction) (spanner.CommitResponse, error)
	// frozenQueryOpts snapshots STATEMENT_TAG and query options for the
	// current implicit abort-retry operation. Cleared when that operation ends.
	frozenQueryOpts *spanner.QueryOptions
	// frozenSQLQueryOpts snapshots STATEMENT_TAG and query options for one
	// SELECT/PROFILE statement, including its explicit abort retries.
	// Cleared when that statement ends. Distinct from frozenQueryOpts so a
	// SELECT cannot inherit or clobber an in-flight DML freeze.
	frozenSQLQueryOpts *spanner.QueryOptions
	// abortRetryWait, if set, replaces interruptible abort backoff. Tests use
	// a deterministic seam; production remains nil.
	abortRetryWait func(context.Context, time.Duration) error

	// heartbeatTicks, if non-nil, replaces the production 5s ticker. Tests
	// send on this channel to release one loop iteration. heartbeatBeforeAcquire
	// runs after the eligibility snapshot and before withReadWriteTransaction;
	// heartbeatAfterAttempt runs after that acquire attempt, including owner
	// mismatch and missing-transaction exits. Neither hook runs under tm.mu.
	heartbeatTicks         <-chan time.Time
	heartbeatBeforeAcquire func()
	heartbeatAfterAttempt  func()

	// nowFunc, if set, replaces time.Now for TRANSACTION_TIMEOUT arming.
	// timeoutAfterExpire runs after a matching owner is retired by expiry,
	// still under tm.mu.
	nowFunc            func() time.Time
	timeoutAfterExpire func(*transactionContext)
	// idleNotice is the one-shot subsequent-command error after idle
	// expiry. idleAfterExpire runs after a matching owner is retired by
	// idle expiry, still under tm.mu.
	idleNotice      error
	idleAfterExpire func(*transactionContext)
	// afterEntryRestore runs after ExecuteStatement drains detached SET LOCAL
	// undo and before the statement-safe retirement barrier. Tests use it to
	// expire an owner at that exact boundary. Production remains nil. The
	// hook must not call Registry.Set.
	afterEntryRestore func()
	// afterLeaveRestore runs after any pre-leave drain and before the
	// atomic final-frame depth transition. Tests use it to expire an
	// owner at that exact gap. Production remains nil. The hook must
	// not call Registry.Set.
	afterLeaveRestore func()
	// afterMutationLimitBeforeFallback runs after a classified SQL-phase
	// mutation-limit failure and original-owner retirement, immediately
	// before leftover-budget checks. Tests use it to cancel the caller
	// context or advance the transaction clock. Production remains nil.
	afterMutationLimitBeforeFallback func()

	// statementDepth is the number of ExecuteStatement frames on this
	// manager. While it is positive, expiry marks expirePending instead of
	// detaching undo, so a later barrier can restore before registry reads
	// or writes. It is not a lock and is not held across RPCs.
	statementDepth int

	// idleCLIHold is the CLI executeStatement/result frame, including
	// pager/error cleanup. It is manager-level so a newly installed owner
	// (BEGIN RW) is covered through output even when the hold started
	// before that owner existed.
	idleCLIHold int

	// savepointEnabled is a private SAVEPOINT capture+command switch for
	// owner-journal integration tests. Public CLI_SAVEPOINT_SUPPORT also
	// enables SAVEPOINT commands and capture. A captured retry-required
	// pending/RW owner can share the same journal without this switch.
	savepointEnabled bool
}

// savedLocalVar is one SET LOCAL undo-log entry.
type savedLocalVar struct {
	name     string // uppercase variable name
	oldValue string // display-string value before SET LOCAL, restored via Registry.Set
}

// newTransactionManager allocates a TransactionManager without publishing
// registry callbacks. Public NewTransactionManager and SessionHandler
// adoption bind those callbacks; USE/DETACH candidates stay unbound until
// the live session is replaced.
func newTransactionManager(client *spanner.Client, sysVars *systemVariables, clientConfig spanner.ClientConfig) *TransactionManager {
	return &TransactionManager{
		client:       client,
		sysVars:      sysVars,
		clientConfig: clientConfig,
	}
}

// NewTransactionManager creates a TransactionManager and binds it as the
// live inTransaction / TRANSACTION_TAG callbacks. SessionHandler candidate
// construction uses newTransactionManager instead.
func NewTransactionManager(client *spanner.Client, sysVars *systemVariables, clientConfig spanner.ClientConfig) *TransactionManager {
	tm := newTransactionManager(client, sysVars, clientConfig)
	bindTransactionManagerCallbacks(sysVars, tm)
	return tm
}

func bindTransactionManagerCallbacks(sv *systemVariables, tm *TransactionManager) {
	if sv == nil || tm == nil {
		return
	}
	sv.inTransaction = tm.InTransaction
	sv.transactionTagView = tm.transactionTagView
	sv.transactionTagSlot = tm.transactionTagSlot
	sv.setTransactionTagSlot = tm.setTransactionTagSlot
	sv.transactionTagWritable = tm.checkTransactionTagSlot
}

// bindLiveSessionCallbacks publishes the live inTransaction / TRANSACTION_TAG
// and inManualBatch callbacks after a session is successfully constructed or
// adopted. Candidate USE/DETACH sessions must not call this; they share
// systemVariables with the live session.
func bindLiveSessionCallbacks(sv *systemVariables, session *Session) {
	if sv == nil || session == nil {
		return
	}
	bindTransactionManagerCallbacks(sv, session.txn)
	sv.inManualBatch = session.batch.IsActive
}

// SetClient replaces the Spanner client under tm.mu. It refuses to replace
// the client while any transaction context exists: the old client is closed
// by the caller, so a live tc (and its heartbeat goroutine) would be left
// using a closed client. Aborted paths that trigger RecreateClient roll back
// or clear the transaction first; recoverable SAVEPOINT abort skips recreation
// while the owner is still attached. This guard turns that ordering from an
// emergent property into an enforced invariant.
func (tm *TransactionManager) SetClient(client *spanner.Client) error {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.tc != nil {
		return fmt.Errorf("cannot replace client during %s transaction", tm.tc.attrs.mode)
	}
	tm.client = client
	return nil
}

// withTransactionContextWithLock is the most generic base method for transaction context manipulation.
// It acquires a write lock and provides direct access to the transaction context pointer,
// allowing atomic read-modify-write operations.
// The function fn receives a pointer to the transaction context pointer, enabling it to replace the entire context.
// NOTE: This is the foundation for all transaction state management operations that modify state.
func (tm *TransactionManager) withTransactionContextWithLock(fn func(tc **transactionContext) error) error {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return fn(&tm.tc)
}

// withTransactionLocked is a generic helper that executes fn while holding the transaction mutex.
// It validates the transaction mode and returns an appropriate error if the mode doesn't match.
// NOTE: The mutex must NOT be held by the caller - this function acquires it.
func (tm *TransactionManager) withTransactionLocked(mode transactionMode, fn func() error) error {
	return tm.withTransactionContextWithLock(func(tcPtr **transactionContext) error {
		if *tcPtr == nil || (*tcPtr).txn == nil || (*tcPtr).attrs.mode != mode {
			switch mode {
			case transactionModeReadWrite:
				return ErrNotInReadWriteTransaction
			case transactionModeReadOnly:
				return ErrNotInReadOnlyTransaction
			default:
				return fmt.Errorf("not in %s transaction", mode)
			}
		}
		return fn()
	})
}

func (tm *TransactionManager) withReadWriteTransaction(fn func(*spanner.ReadWriteStmtBasedTransaction) error) error {
	// Reuse withReadWriteTransactionContext, ignoring the context parameter
	return tm.withReadWriteTransactionContext(func(txn *spanner.ReadWriteStmtBasedTransaction, _ *transactionContext) error {
		return fn(txn)
	})
}

// withReadWriteTransactionContext executes fn with both the transaction and context under mutex protection.
// This allows safe access to both the transaction and its context fields.
func (tm *TransactionManager) withReadWriteTransactionContext(fn func(*spanner.ReadWriteStmtBasedTransaction, *transactionContext) error) error {
	return tm.withTransactionLocked(transactionModeReadWrite, func() error {
		// At this point, we know tc is not nil and mode is correct (validated by withTransactionLocked)
		// Type assert the transaction safely
		txn, ok := tm.tc.txn.(*spanner.ReadWriteStmtBasedTransaction)
		if !ok {
			// This should never happen if the mode check is correct, but handle it defensively
			return fmt.Errorf("internal error: transaction has incorrect type for read-write mode (got %T)", tm.tc.txn)
		}
		return fn(txn, tm.tc)
	})
}

// withReadOnlyTransaction executes fn with the current read-only transaction under mutex protection.
// Returns ErrNotInReadOnlyTransaction if not in a read-only transaction.
func (tm *TransactionManager) withReadOnlyTransaction(fn func(*spanner.ReadOnlyTransaction) error) error {
	return tm.withTransactionLocked(transactionModeReadOnly, func() error {
		// At this point, we know tc is not nil and mode is correct (validated by withTransactionLocked)
		// Type assert the transaction safely
		txn, ok := tm.tc.txn.(*spanner.ReadOnlyTransaction)
		if !ok {
			// This should never happen if the mode check is correct, but handle it defensively
			return fmt.Errorf("internal error: transaction has incorrect type for read-only mode (got %T)", tm.tc.txn)
		}
		return fn(txn)
	})
}

// withReadOnlyTransactionOrStart executes fn with a read-only transaction.
// If already in a read-only transaction, uses it.
// If not in any transaction, starts a new read-only transaction and closes it after fn completes.
// If a transaction is pending (BEGIN without a mode yet), runs fn on a separate temporary read-only
// transaction, so the pending transaction stays open for the statements that follow.
// If in a read-write transaction, returns an error as INFORMATION_SCHEMA queries cannot be used there.
//
// IMPORTANT: The callback fn must NOT call methods that try to acquire the transaction mutex
// (e.g., RunQueryWithStats). Only use methods designed for transaction contexts
// or direct transaction operations (like txn.Query).
func (tm *TransactionManager) withReadOnlyTransactionOrStart(ctx context.Context, fn func(*spanner.ReadOnlyTransaction) error) error {
	// First try to use existing RO transaction
	err := tm.withReadOnlyTransaction(fn)
	if err != ErrNotInReadOnlyTransaction {
		// Either succeeded with existing transaction or different error
		return err
	}

	// BeginReadOnlyTransaction would convert the pending owner, and closing it
	// afterwards would silently end the user's transaction.
	if tm.InPendingTransaction() {
		return tm.withTemporaryReadOnlyTransaction(fn)
	}

	// Not in RO transaction, start one
	_, err = tm.BeginReadOnlyTransaction(ctx, timestampBoundUnspecified, 0, time.Time{}, sppb.RequestOptions_PRIORITY_UNSPECIFIED)
	if err != nil {
		return fmt.Errorf("failed to begin read-only transaction: %w", err)
	}
	defer func() {
		_ = tm.CloseReadOnlyTransaction()
	}()

	// Now execute within the transaction we created
	return tm.withReadOnlyTransaction(fn)
}

// withTemporaryReadOnlyTransaction executes fn with a read-only transaction that is never
// installed as the session's transaction. READ_ONLY_STALENESS still applies.
func (tm *TransactionManager) withTemporaryReadOnlyTransaction(fn func(*spanner.ReadOnlyTransaction) error) error {
	if err := tm.ValidateDatabaseOperation(); err != nil {
		return err
	}
	txn := tm.client.ReadOnlyTransaction().WithTimestampBound(tm.resolveTimestampBound(timestampBoundUnspecified, 0, time.Time{}))
	defer txn.Close()
	return fn(txn)
}

// pushLocalVarUndo appends a SET LOCAL undo entry for the current transaction.
// It fails if no transaction is active, because the entry would never be replayed.
// name must be the canonical registry identity (def.name), not a user alias.
func (tm *TransactionManager) pushLocalVarUndo(name, oldValue string) error {
	return tm.withTransactionContextWithLock(func(tcPtr **transactionContext) error {
		if *tcPtr == nil {
			return ErrNoTransaction
		}
		(*tcPtr).localVarUndo = append((*tcPtr).localVarUndo, savedLocalVar{name: name, oldValue: oldValue})
		return nil
	})
}

// retireLocalVarUndo drops undo entries for canonical after a successful
// ordinary SET. A later SET LOCAL then saves the new session value. Only the
// undo slice is touched under mu; setters are not called here because they may
// inspect transaction state and tm.mu is not reentrant.
func (tm *TransactionManager) retireLocalVarUndo(canonical string) {
	_ = tm.withTransactionContextWithLock(func(tcPtr **transactionContext) error {
		if *tcPtr == nil || len((*tcPtr).localVarUndo) == 0 {
			return nil
		}
		(*tcPtr).localVarUndo = slices.DeleteFunc((*tcPtr).localVarUndo, func(e savedLocalVar) bool {
			return e.name == canonical
		})
		return nil
	})
}

// pendingRestoreBlocksNewOwnerLocked reports that an expired owner left
// detached SET LOCAL undo and no live owner exists. Caller must hold tm.mu.
func (tm *TransactionManager) pendingRestoreBlocksNewOwnerLocked() bool {
	return tm.tc == nil && len(tm.pendingLocalVarRestore) > 0
}

func (tm *TransactionManager) expirePendingBlocksLocked() bool {
	return tm.tc != nil && tm.tc.expirePending
}

// enterStatement marks an ExecuteStatement frame so expiry defers undo
// detach. It does not take a statement lock and must not be held across
// an RPC as a mutex.
func (tm *TransactionManager) enterStatement() {
	if tm == nil {
		return
	}
	tm.mu.Lock()
	tm.statementDepth++
	tm.mu.Unlock()
}

// leaveStatement drops one ExecuteStatement frame. The final-frame
// depth transition and the decision to retire an expire-pending owner
// share one tm.mu critical section so a timeout callback cannot observe
// depth>0, mark expirePending, and then be left at depth 0 with no
// watcher. Nested frames only decrement. Registry restore stays outside
// the lock; timer callbacks never call Registry.Set.
func (tm *TransactionManager) leaveStatement() {
	if tm == nil {
		return
	}
	if tm.afterLeaveRestore != nil {
		tm.afterLeaveRestore()
	}
	tm.mu.Lock()
	if tm.statementDepth > 0 {
		tm.statementDepth--
	}
	if tm.statementDepth == 0 && tm.expirePendingBlocksLocked() {
		if !tm.retireIdleIfPendingLocked() {
			tm.retireTransactionContextLocked()
		}
	} else if tm.statementDepth == 0 && tm.tc != nil {
		tm.maybeRearmOrExpireIdleLocked(tm.tc)
	}
	tm.mu.Unlock()
	tm.restoreLocalVarsIfIdle()
}

// syncExpiredOwnerRestore is the owner-aware statement/retirement barrier.
// An expire-pending owner is retired under tm.mu, then detached SET LOCAL
// undo is restored outside the lock. Call this before reading statement
// defaults, applying ordinary SET/RESET, or installing a replacement
// owner. Timer goroutines never call Registry.Set.
func (tm *TransactionManager) syncExpiredOwnerRestore() {
	if tm == nil {
		return
	}
	tm.mu.Lock()
	if tm.expirePendingBlocksLocked() {
		if !tm.retireIdleIfPendingLocked() {
			tm.retireTransactionContextLocked()
		}
	}
	tm.mu.Unlock()
	tm.restoreLocalVarsIfIdle()
}

// withOwnerInstallAfterRestore restores detached SET LOCAL undo, then runs
// fn under tm.mu only when a new owner would not snapshot unrestored LOCAL
// values. Replay stays outside tm.mu because setters may inspect transaction
// state. Expiry during a statement marks expirePending; this loop retires
// that owner and restores before fn reads defaults or installs. A naked
// inExec flag without owner-aware restore is not this protocol.
func (tm *TransactionManager) withOwnerInstallAfterRestore(fn func() error) error {
	for {
		tm.syncExpiredOwnerRestore()
		var retry bool
		err := tm.withTransactionContextWithLock(func(**transactionContext) error {
			if tm.expirePendingBlocksLocked() || tm.pendingRestoreBlocksNewOwnerLocked() {
				retry = true
				return nil
			}
			return fn()
		})
		if retry {
			continue
		}
		return err
	}
}

// restoreLocalVarsIfIdle replays detached SET LOCAL undo once no transaction
// context remains. This is the serialized session/CLI safe point: timer
// goroutines never call Registry.Set. Session.ExecuteStatement and
// syncExpiredOwnerRestore drain pending undo here before reading execution
// defaults, applying SET/RESET, or creating a new owner, and again after
// the statement (including an in-flight operation that returns after
// cancellation). Owner-install paths also drain via
// withOwnerInstallAfterRestore. Session.Close also drains. Direct manager
// calls do not acquire a new automatic restoration contract. Replay happens
// outside tm.mu because variable setters may themselves inspect transaction
// state. Nested ExecuteStatement does not restore while a live (not
// expire-pending) transaction is still active.
func (tm *TransactionManager) restoreLocalVarsIfIdle() {
	var entries []savedLocalVar
	_ = tm.withTransactionContextWithLock(func(tcPtr **transactionContext) error {
		if *tcPtr != nil || len(tm.pendingLocalVarRestore) == 0 {
			return nil
		}
		entries = tm.pendingLocalVarRestore
		tm.pendingLocalVarRestore = nil
		return nil
	})

	// Replay in reverse so that for a variable set twice, the value saved by the
	// first SET LOCAL wins.
	for _, e := range slices.Backward(entries) {
		if err := tm.sysVars.Registry.Set(e.name, e.oldValue, false); err != nil {
			// SET LOCAL verified at set time that the saved value round-trips
			// through the setter, so a failure here means session state changed
			// underneath us; the variable keeps its transaction-local value.
			slog.Warn("failed to restore SET LOCAL variable after transaction end",
				"name", e.name, "value", e.oldValue, "err", err)
		}
	}
}

// retireTransactionContextLocked stops heartbeat, detaches SET LOCAL undo into
// pendingLocalVarRestore, discards this owner's automatic DML, and clears tc.
// Caller must hold tm.mu. Safe when tc is already nil. Does not call
// registry setters.
func (tm *TransactionManager) retireTransactionContextLocked() {
	if tm.tc == nil {
		return
	}
	tm.tc.Close()
	if n := len(tm.tc.localVarUndo); n > 0 {
		tm.pendingLocalVarRestore = append(tm.pendingLocalVarRestore, tm.tc.localVarUndo...)
		tm.tc.localVarUndo = nil
	}
	tm.tc.autoDML = nil
	tm.tc = nil
}

// activateTransactionLocked installs an SDK handle and resolved attributes on
// the existing pending context, or allocates a new context when idle. Pending
// SET LOCAL undo is left on the object. Caller must hold tm.mu.
func (tm *TransactionManager) activateTransactionLocked(attrs transactionAttributes, txn transaction) *transactionContext {
	owner := tm.tc
	if owner == nil {
		owner = &transactionContext{}
		tm.tc = owner
	}
	owner.attrs = attrs
	owner.publishPhysical(txn)
	return owner
}

func (tc *transactionContext) publishPhysical(txn transaction) {
	if tc == nil {
		return
	}
	tc.txn = txn
	tc.attempt++
}

// clearTransactionContext atomically clears the transaction context.
// This is equivalent to setTransactionContext(nil) but more expressive.
func (tm *TransactionManager) clearTransactionContext() {
	_ = tm.withTransactionContextWithLock(func(tcPtr **transactionContext) error {
		tm.retireTransactionContextLocked()
		tm.idleNotice = nil
		return nil
	})
}

// hasLiveLogicalOwner reports whether a logical transaction owner is still
// attached. Recoverable SAVEPOINT abort keeps the owner for ROLLBACK TO;
// terminal abort paths retire it before Cli.executeStatement recreates the
// client (capture off, no checkpoint, or reconstruction/commit ended it).
func (tm *TransactionManager) hasLiveLogicalOwner() bool {
	if tm == nil {
		return false
	}
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.tc != nil
}

// TransactionState returns the current transaction mode and whether a transaction is active.
// This consolidates multiple transaction state checks into a single method.
func (tm *TransactionManager) TransactionState() (mode transactionMode, isActive bool) {
	attrs := tm.TransactionAttrsWithLock()
	isActive = attrs.mode != transactionModeUndetermined && attrs.mode != ""
	return attrs.mode, isActive
}

// showTransactionState is a side-effect-free snapshot for SHOW TRANSACTION.
// A live logical owner (pending, active RO/RW, or SAVEPOINT recovery-required)
// supplies isolation and read-only from that owner. When idle, the values are
// the next-transaction defaults DEFAULT_ISOLATION_LEVEL and READONLY.
func (tm *TransactionManager) showTransactionState() (isolation sppb.TransactionOptions_IsolationLevel, readOnly bool) {
	if tm == nil {
		return sppb.TransactionOptions_ISOLATION_LEVEL_UNSPECIFIED, false
	}
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	if tm.tc != nil {
		return tm.tc.attrs.isolationLevel, tm.tc.attrs.mode == transactionModeReadOnly
	}
	if tm.sysVars == nil {
		return sppb.TransactionOptions_ISOLATION_LEVEL_UNSPECIFIED, false
	}
	return tm.sysVars.Transaction.DefaultIsolationLevel, tm.sysVars.Transaction.ReadOnly
}

// TransactionAttrsWithLock returns a copy of all transaction attributes.
// This allows safe inspection of transaction state without holding the mutex.
// If no transaction is active, returns a zero-value struct with mode=transactionModeUndetermined.
//
// Design decision: This method uses RLock for read-only access, allowing
// concurrent reads of transaction state.
//
// Naming convention:
// - TransactionAttrsWithLock() - Acquires read lock internally (this method)
// - transactionAttrsLocked() - Assumes caller holds lock (read or write)
func (tm *TransactionManager) TransactionAttrsWithLock() transactionAttributes {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	return tm.transactionAttrsLocked()
}

// transactionAttrsLocked returns transaction attributes without locking.
// Caller must hold tm.mu.
//
// IMPORTANT: This method exists to prevent deadlocks in DML execution paths.
// The withTransactionLocked method holds mu and calls callbacks that may
// need to access transaction attributes. Using TransactionAttrsWithLock() in those
// callbacks would attempt to acquire mu again, causing a deadlock since
// Go mutexes are not reentrant.
//
// Example deadlock scenario:
// 1. withTransactionLocked acquires mu
// 2. Calls callback (e.g., runUpdateOnTransaction)
// 3. Callback calls TransactionAttrsWithLock() which tries to acquire mu
// 4. Deadlock occurs
//
// Always use this locked version when already holding mu.
func (tm *TransactionManager) transactionAttrsLocked() transactionAttributes {
	if tm.tc == nil {
		// Return zero-value struct (mode will be transactionModeUndetermined = "")
		return transactionAttributes{}
	}

	// Return a copy of the attributes
	return tm.tc.attrs
}

// TransactionMode returns the current transaction mode.
// Deprecated: Use TransactionState() for new code.
func (tm *TransactionManager) TransactionMode() transactionMode {
	mode, _ := tm.TransactionState()
	return mode
}

// InReadWriteTransaction returns true if the session is running read-write transaction.
func (tm *TransactionManager) InReadWriteTransaction() bool {
	mode, _ := tm.TransactionState()
	return mode == transactionModeReadWrite
}

// transactionTagView reports the applied RW owner tag, or the next-owner slot
// when no physical RW owner exists. Mode and tag are read in one lock snapshot.
func (tm *TransactionManager) transactionTagView() string {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	if tm.tc != nil && tm.tc.attrs.mode == transactionModeReadWrite {
		return tm.tc.attrs.tag
	}
	if tm.sysVars == nil {
		return ""
	}
	return tm.sysVars.Transaction.TransactionTag
}

// transactionTagSlot reports the writable next-owner slot under the same lock
// as set/check. RESET capture and equality use this, not SHOW.
func (tm *TransactionManager) transactionTagSlot() string {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	if tm.sysVars == nil {
		return ""
	}
	return tm.sysVars.Transaction.TransactionTag
}

// checkTransactionTagSlot reports whether the next-owner slot can be written
// without mutating it. Used by RESET prepare.
func (tm *TransactionManager) checkTransactionTagSlot() error {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	if tm.tc != nil && tm.tc.attrs.mode == transactionModeReadWrite {
		return errTransactionTagInReadWrite
	}
	return nil
}

// setTransactionTagSlot writes the next-owner slot, or rejects the write while
// a physical RW owner exists. Guard and mutation share one critical section.
func (tm *TransactionManager) setTransactionTagSlot(value string) error {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.tc != nil && tm.tc.attrs.mode == transactionModeReadWrite {
		return errTransactionTagInReadWrite
	}
	if tm.sysVars == nil {
		return errors.New("TRANSACTION_TAG requires a session")
	}
	tm.sysVars.Transaction.TransactionTag = value
	return nil
}

// InReadOnlyTransaction returns true if the session is running read-only transaction.
func (tm *TransactionManager) InReadOnlyTransaction() bool {
	mode, _ := tm.TransactionState()
	return mode == transactionModeReadOnly
}

// InPendingTransaction returns true if the session is running pending transaction.
func (tm *TransactionManager) InPendingTransaction() bool {
	mode, _ := tm.TransactionState()
	return mode == transactionModePending
}

// InTransaction returns true if the session is running transaction.
func (tm *TransactionManager) InTransaction() bool {
	_, isActive := tm.TransactionState()
	return isActive
}

// GetTransactionFlagsWithLock returns multiple transaction state flags in a single lock acquisition.
// This is useful for avoiding multiple lock acquisitions when checking different transaction states.
// Acquires RLock for concurrent read access.
func (tm *TransactionManager) GetTransactionFlagsWithLock() (inTransaction bool, inReadWriteTransaction bool) {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	if tm.tc == nil {
		return false, false
	}

	inTransaction = true
	inReadWriteTransaction = tm.tc.attrs.mode == transactionModeReadWrite
	return inTransaction, inReadWriteTransaction
}

func (tm *TransactionManager) resolveTransactionPriority(priority sppb.RequestOptions_Priority) sppb.RequestOptions_Priority {
	if priority == sppb.RequestOptions_PRIORITY_UNSPECIFIED {
		return tm.sysVars.Query.RPCPriority
	}
	return priority
}

func (tm *TransactionManager) resolveTransactionIsolationLevel(level sppb.TransactionOptions_IsolationLevel) sppb.TransactionOptions_IsolationLevel {
	if level == sppb.TransactionOptions_ISOLATION_LEVEL_UNSPECIFIED {
		return tm.sysVars.Transaction.DefaultIsolationLevel
	}
	return level
}

// effectiveCommitPriority returns the Commit RPC priority frozen into
// TransactionOptions. UNSPECIFIED inherits the already-resolved transaction
// RPC priority; it must not re-read a later session RPC_PRIORITY.
func effectiveCommitPriority(vars *systemVariables, txnPriority sppb.RequestOptions_Priority) sppb.RequestOptions_Priority {
	if vars != nil && vars.Transaction.CommitPriority != sppb.RequestOptions_PRIORITY_UNSPECIFIED {
		return vars.Transaction.CommitPriority
	}
	return txnPriority
}

// keepTransactionAlive reports the session keepalive policy. A nil vars
// pointer preserves the historical enabled default.
func keepTransactionAlive(vars *systemVariables) bool {
	return vars == nil || vars.Transaction.KeepTransactionAlive
}

func transactionOptions(vars *systemVariables, priority sppb.RequestOptions_Priority, isolationLevel sppb.TransactionOptions_IsolationLevel, tag string) spanner.TransactionOptions {
	return spanner.TransactionOptions{
		CommitOptions:               spanner.CommitOptions{ReturnCommitStats: vars.Transaction.ReturnCommitStats, MaxCommitDelay: vars.Transaction.MaxCommitDelay},
		CommitPriority:              effectiveCommitPriority(vars, priority),
		TransactionTag:              tag,
		ExcludeTxnFromChangeStreams: vars.Transaction.ExcludeTxnFromChangeStreams,
		IsolationLevel:              isolationLevel,
		ReadLockMode:                vars.Transaction.ReadLockMode,
	}
}

// BeginPendingTransaction starts pending transaction.
// The actual start of the transaction is delayed until the first operation in the transaction is executed.
func (tm *TransactionManager) BeginPendingTransaction(ctx context.Context, isolationLevel sppb.TransactionOptions_IsolationLevel, priority sppb.RequestOptions_Priority) error {
	return tm.withOwnerInstallAfterRestore(func() error {
		if tm.tc != nil {
			return fmt.Errorf("%s transaction is already running", tm.tc.attrs.mode)
		}
		// Resolve after the restore barrier so an expired owner's LOCAL
		// priority/isolation cannot freeze into the replacement.
		resolvedIsolationLevel := tm.resolveTransactionIsolationLevel(isolationLevel)
		resolvedPriority := tm.resolveTransactionPriority(priority)
		tm.tc = &transactionContext{
			attrs: transactionAttributes{
				mode:           transactionModePending,
				priority:       resolvedPriority,
				isolationLevel: resolvedIsolationLevel,
			},
		}
		snapshotTransactionTimeoutLocked(tm.tc, tm.sysVars)
		snapshotIdleTimeoutLocked(tm.tc, tm.sysVars)
		snapshotDdlInTransactionModeLocked(tm.tc, tm.sysVars)
		snapshotRetryAbortsLocked(tm.tc, tm.sysVars)
		tm.ensureReplayLocked()
		return nil
	})
}

// DetermineTransactionLocked determines the type of transaction to start based on the pending transaction
// and system variables. It returns the timestamp for read-only transactions or a zero time for read-write transactions.
// Caller must hold tm.mu.
func (tm *TransactionManager) DetermineTransactionLocked(ctx context.Context) (time.Time, error) {
	var zeroTime time.Time

	// Check if there's a pending transaction
	if tm.tc == nil || tm.tc.attrs.mode != transactionModePending {
		return zeroTime, nil
	}

	priority := tm.tc.attrs.priority
	isolationLevel := tm.tc.attrs.isolationLevel

	// Determine transaction type based on system variables
	if tm.sysVars.Transaction.ReadOnly {
		// Start a read-only transaction with the pending transaction's priority
		return tm.BeginReadOnlyTransactionLocked(ctx, timestampBoundUnspecified, 0, time.Time{}, priority)
	}

	// Start a read-write transaction with the pending transaction's isolation level and priority
	if err := tm.BeginReadWriteTransactionLocked(ctx, isolationLevel, priority); err != nil {
		return zeroTime, err
	}
	tm.ensureReplayLocked()
	return zeroTime, nil
}

// DetermineTransaction determines the type of transaction to start based on the pending transaction
// and system variables. It returns the timestamp for read-only transactions or a zero time for read-write transactions.
func (tm *TransactionManager) DetermineTransaction(ctx context.Context) (time.Time, error) {
	var result time.Time
	err := tm.withTransactionContextWithLock(func(tcPtr **transactionContext) error {
		ts, err := tm.DetermineTransactionLocked(ctx)
		result = ts
		return err
	})
	return result, err
}

// DetermineTransactionAndState determines transaction and returns both the timestamp and current transaction state.
// This combines DetermineTransaction and InTransaction checks in a single lock acquisition.
func (tm *TransactionManager) DetermineTransactionAndState(ctx context.Context) (time.Time, bool, error) {
	var result time.Time
	var inTransaction bool
	err := tm.withTransactionContextWithLock(func(tcPtr **transactionContext) error {
		ts, err := tm.DetermineTransactionLocked(ctx)
		result = ts
		if err != nil {
			return err
		}
		// Check if we're in a transaction after determining
		inTransaction = *tcPtr != nil
		return nil
	})
	return result, inTransaction, err
}

// ValidateDatabaseOperation checks whether the TransactionManager has a valid client.
func (tm *TransactionManager) ValidateDatabaseOperation() error {
	if tm.client == nil {
		return errors.New("database operation requires a database connection")
	}
	return nil
}

// BeginReadWriteTransactionLocked starts read-write transaction.
// Caller must hold tm.mu.
func (tm *TransactionManager) BeginReadWriteTransactionLocked(ctx context.Context, isolationLevel sppb.TransactionOptions_IsolationLevel, priority sppb.RequestOptions_Priority) error {
	if err := tm.ValidateDatabaseOperation(); err != nil {
		return err
	}

	// Capture the next-owner slot under the constructor lock. Do not consume
	// until the SDK transaction is successfully created.
	tag := ""
	if tm.sysVars != nil {
		tag = tm.sysVars.Transaction.TransactionTag
	}

	resolvedPriority := tm.resolveTransactionPriority(priority)
	resolvedIsolationLevel := tm.resolveTransactionIsolationLevel(isolationLevel)
	opts := transactionOptions(tm.sysVars, resolvedPriority, resolvedIsolationLevel, tag)

	// Check for existing transaction
	createdOwner := false
	if tm.tc != nil && tm.tc.attrs.mode != transactionModePending {
		return fmt.Errorf("%s transaction is already running", tm.tc.attrs.mode)
	}
	if tm.tc == nil {
		tm.tc = &transactionContext{}
		snapshotTransactionTimeoutLocked(tm.tc, tm.sysVars)
		snapshotIdleTimeoutLocked(tm.tc, tm.sysVars)
		snapshotDdlInTransactionModeLocked(tm.tc, tm.sysVars)
		snapshotRetryAbortsLocked(tm.tc, tm.sysVars)
		createdOwner = true
	}

	// Start the logical budget before constructor BeginTransaction. Merely
	// allocating the owner or taking a multiplexed session is not enough;
	// the statement-based SDK constructor issues an explicit BeginTransaction
	// RPC (v1.95.0 ReadWriteStmtBasedTransaction.isDefaultInlinedBegin=false).
	ctx, cancelDeadline := tm.armAndBindDeadlineLocked(ctx)
	defer cancelDeadline()

	// Construct/validate the SDK handle before mutating pending attributes.
	// Failure retains pending identity, SET LOCAL undo, the next-owner tag
	// slot, and an already-armed budget. A freshly allocated idle owner is
	// discarded so failed construction still leaves no transaction.
	txn, err := spanner.NewReadWriteStmtBasedTransactionWithOptions(ctx, tm.client, opts)
	if err != nil {
		if createdOwner {
			tm.retireTransactionContextLocked()
		}
		return annotateTransactionTimeout(err, tm.tc)
	}
	if tm.sysVars != nil {
		tm.sysVars.Transaction.TransactionTag = ""
	}

	// Keep the pending pointer through activation. The heartbeat loop closes
	// over this owner so a delayed tick cannot borrow a later replacement (#922).
	owner := tm.activateTransactionLocked(transactionAttributes{
		mode:           transactionModeReadWrite,
		tag:            tag,
		priority:       resolvedPriority,
		isolationLevel: resolvedIsolationLevel,
	}, txn)
	owner.ctorOpts = freezeTxnCtor(opts)
	owner.keepAliveDisabled = !keepTransactionAlive(tm.sysVars)
	owner.heartbeatFunc = func(ctx context.Context, startedAttempt uint64) {
		tm.startHeartbeat(ctx, owner, startedAttempt)
	}

	// A successful constructor that acquired a server transaction starts
	// the idle quiet interval. Constructor firstUse still does not reset
	// an already-running idle clock (note is a rearm of the same command).
	tm.noteIdleUserWorkLocked(true)

	// Heartbeat will be started by EnableHeartbeat() after the first operation.
	// For implicit transactions, they commit immediately so heartbeat isn't needed.
	return nil
}

// BeginReadWriteTransaction starts read-write transaction.
func (tm *TransactionManager) BeginReadWriteTransaction(ctx context.Context, isolationLevel sppb.TransactionOptions_IsolationLevel, priority sppb.RequestOptions_Priority) error {
	return tm.withOwnerInstallAfterRestore(func() error {
		if err := tm.BeginReadWriteTransactionLocked(ctx, isolationLevel, priority); err != nil {
			return err
		}
		tm.ensureReplayLocked()
		return nil
	})
}

// commitReadWritePhysicalLocked issues Commit without retiring the owner.
// attempted is true only after a Commit RPC or commitOverride. Caller must
// hold tm.mu. Early admission, recovery, or flush errors leave the owner attached.
func (tm *TransactionManager) commitReadWritePhysicalLocked(ctx context.Context) (resp spanner.CommitResponse, err error, attempted bool) {
	if tm.tc == nil || tm.tc.attrs.mode != transactionModeReadWrite {
		return spanner.CommitResponse{}, ErrNotInReadWriteTransaction, false
	}
	if err := tm.rejectIfRecoveringLocked(); err != nil {
		return spanner.CommitResponse{}, err, false
	}
	if tm.tc.txn == nil {
		return spanner.CommitResponse{}, ErrNotInReadWriteTransaction, false
	}

	rwTxn, ok := tm.tc.txn.(*spanner.ReadWriteStmtBasedTransaction)
	if !ok {
		return spanner.CommitResponse{}, ErrNotInReadWriteTransaction, false
	}

	ctx, cancelDeadline := tm.armAndBindDeadlineLocked(ctx)
	defer cancelDeadline()
	owner := tm.tc

	if _, _, err := tm.flushAutomaticDMLLocked(ctx); err != nil {
		return spanner.CommitResponse{}, annotateTransactionTimeout(err, owner), false
	}

	if tm.commitOverride != nil {
		// Simulated call result, not an observed Commit RPC failure.
		resp, err = tm.commitOverride(ctx, rwTxn)
	} else {
		resp, err = rwTxn.CommitWithReturnResp(ctx)
	}
	err = annotateTransactionTimeout(err, owner)
	return resp, err, true
}

// CommitReadWriteTransactionLocked commits the current read-write transaction.
// A successful Commit or a non-retryable attempted Commit retires the owner.
// Eligible explicit ABORTED retries reconstruct and replay first. Recovery
// or flush admission errors do not retire.
func (tm *TransactionManager) CommitReadWriteTransactionLocked(ctx context.Context) (spanner.CommitResponse, error) {
	commitOwner := tm.tc
	for {
		resp, err, attempted := tm.commitReadWritePhysicalLocked(ctx)
		if err == nil {
			if attempted && tm.tc == commitOwner && tm.tc != nil {
				tm.retireTransactionContextLocked()
			}
			return resp, nil
		}
		if recovered, recErr := tm.recoverExplicitAbortLocked(ctx, err, false); recovered {
			continue
		} else if recErr != err {
			err = recErr
		}
		// Recovery unlocks during backoff. A replacement owner created in
		// that window is not the Commit that failed; leave it untouched.
		if attempted && tm.tc == commitOwner && tm.tc != nil {
			if !tm.capturingLocked() || tm.tc.replay == nil || !tm.tc.replay.needsRecovery() {
				tm.retireTransactionContextLocked()
			}
		}
		return resp, err
	}
}

// CommitReadWriteTransaction commits read-write transaction and returns commit timestamp if successful.
func (tm *TransactionManager) CommitReadWriteTransaction(ctx context.Context) (spanner.CommitResponse, error) {
	var resp spanner.CommitResponse
	err := tm.withTransactionContextWithLock(func(tcPtr **transactionContext) error {
		var commitErr error
		resp, commitErr = tm.CommitReadWriteTransactionLocked(ctx)
		return commitErr
	})
	return resp, err
}

// RollbackReadWriteTransactionLocked rollbacks read-write transaction.
// Caller must hold tm.mu.
func (tm *TransactionManager) RollbackReadWriteTransactionLocked(ctx context.Context) error {
	if tm.tc == nil || tm.tc.attrs.mode != transactionModeReadWrite {
		return ErrNotInReadWriteTransaction
	}
	if tm.tc.txn == nil {
		if tm.capturingLocked() && tm.tc.replay.needsRecovery() {
			tm.retireTransactionContextLocked()
			return nil
		}
		return ErrNotInReadWriteTransaction
	}

	rwTxn, ok := tm.tc.txn.(*spanner.ReadWriteStmtBasedTransaction)
	if !ok {
		return ErrNotInReadWriteTransaction
	}

	rwTxn.Rollback(ctx)

	tm.retireTransactionContextLocked()

	return nil
}

// RollbackReadWriteTransaction rollbacks read-write transaction.
func (tm *TransactionManager) RollbackReadWriteTransaction(ctx context.Context) error {
	return tm.withTransactionContextWithLock(func(tcPtr **transactionContext) error {
		return tm.RollbackReadWriteTransactionLocked(ctx)
	})
}

// resolveTimestampBound returns the effective timestamp bound for a read-only transaction.
func (tm *TransactionManager) resolveTimestampBound(typ timestampBoundType, staleness time.Duration, timestamp time.Time) spanner.TimestampBound {
	tb := spanner.StrongRead()
	switch typ {
	case strong:
		tb = spanner.StrongRead()
	case exactStaleness:
		tb = spanner.ExactStaleness(staleness)
	case readTimestamp:
		tb = spanner.ReadTimestamp(timestamp)
	default:
		if tm.sysVars.Query.ReadOnlyStaleness != nil {
			tb = *tm.sysVars.Query.ReadOnlyStaleness
		}
	}
	return tb
}

// BeginReadOnlyTransactionLocked starts read-only transaction and returns the snapshot timestamp for the transaction if successful.
// Caller must hold tm.mu.
func (tm *TransactionManager) BeginReadOnlyTransactionLocked(ctx context.Context, typ timestampBoundType, staleness time.Duration, timestamp time.Time, priority sppb.RequestOptions_Priority) (time.Time, error) {
	if err := tm.ValidateDatabaseOperation(); err != nil {
		return time.Time{}, err
	}

	tb := tm.resolveTimestampBound(typ, staleness, timestamp)
	resolvedPriority := tm.resolveTransactionPriority(priority)

	// Check for existing transaction
	if tm.tc != nil && tm.tc.attrs.mode != transactionModePending {
		return time.Time{}, fmt.Errorf("%s transaction is already running", tm.tc.attrs.mode)
	}

	txn := tm.client.ReadOnlyTransaction().WithTimestampBound(tb)

	// Because google-cloud-go/spanner defers calling BeginTransaction RPC until an actual query is run,
	// we explicitly run a "SELECT 1" query so that we can determine the timestamp of read-only transaction.
	opts := spanner.QueryOptions{
		Priority:            resolvedPriority,
		DirectedReadOptions: tm.sysVars.Query.DirectedRead,
	}
	if _, _, _, _, err := consumeRowIterDiscard(txn.QueryWithOptions(ctx, spanner.NewStatement("SELECT 1"), opts)); err != nil {
		txn.Close()
		return time.Time{}, err
	}

	// Get timestamp first to ensure the transaction is valid
	resultTimestamp, err := txn.Timestamp()
	if err != nil {
		txn.Close()
		return time.Time{}, err
	}

	owner := tm.activateTransactionLocked(transactionAttributes{
		mode:     transactionModeReadOnly,
		priority: resolvedPriority,
	}, txn)
	snapshotTransactionTimeoutLocked(tm.tc, tm.sysVars)
	snapshotIdleTimeoutLocked(tm.tc, tm.sysVars)
	snapshotDdlInTransactionModeLocked(owner, tm.sysVars)
	tm.noteIdleUserWorkLocked(true)

	return resultTimestamp, nil
}

// BeginReadOnlyTransaction starts read-only transaction and returns the snapshot timestamp for the transaction if successful.
func (tm *TransactionManager) BeginReadOnlyTransaction(ctx context.Context, typ timestampBoundType, staleness time.Duration, timestamp time.Time, priority sppb.RequestOptions_Priority) (time.Time, error) {
	var resultTimestamp time.Time
	err := tm.withOwnerInstallAfterRestore(func() error {
		ts, err := tm.BeginReadOnlyTransactionLocked(ctx, typ, staleness, timestamp, priority)
		if err != nil {
			return err
		}
		tm.ensureReplayLocked()
		resultTimestamp = ts
		return nil
	})
	return resultTimestamp, err
}

// closeTransactionWithMode closes a transaction of the specified mode.
// It validates the transaction mode and performs appropriate cleanup.
// The closeFn receives the transaction object to avoid direct tc access.
// closeFn can be nil for transaction types that don't require specific cleanup (e.g., pending transactions).
func (tm *TransactionManager) closeTransactionWithMode(mode transactionMode, closeFn func(txn transaction) error) error {
	return tm.withTransactionContextWithLock(func(tcPtr **transactionContext) error {
		if *tcPtr == nil || (*tcPtr).attrs.mode != mode {
			switch mode {
			case transactionModeReadWrite:
				return ErrNotInReadWriteTransaction
			case transactionModeReadOnly:
				return ErrNotInReadOnlyTransaction
			case transactionModePending:
				return ErrNotInPendingTransaction
			default:
				return fmt.Errorf("not in %s transaction", mode)
			}
		}

		// Execute the close function if provided
		if closeFn != nil && (*tcPtr).txn != nil {
			if err := closeFn((*tcPtr).txn); err != nil {
				return err
			}
		}

		tm.retireTransactionContextLocked()
		return nil
	})
}

// CloseReadOnlyTransaction closes a running read-only transaction.
func (tm *TransactionManager) CloseReadOnlyTransaction() error {
	return tm.closeTransactionWithMode(transactionModeReadOnly, func(txn transaction) error {
		// The transaction is passed as a parameter, maintaining encapsulation
		roTxn, ok := txn.(*spanner.ReadOnlyTransaction)
		if !ok {
			// This should never happen given the mode check in closeTransactionWithMode,
			// but we handle it explicitly to prevent resource leaks
			return fmt.Errorf("internal error: transaction object has incorrect type for read-only mode (got %T)", txn)
		}
		roTxn.Close()
		return nil
	})
}

// ClosePendingTransaction closes a pending transaction.
func (tm *TransactionManager) ClosePendingTransaction() error {
	// Pending transactions don't have an underlying transaction to close
	return tm.closeTransactionWithMode(transactionModePending, nil)
}

// runQueryWithStatsOnTransaction executes a query on the given transaction with statistics
// This is a helper function to be used within transaction closures to avoid direct tc access
// NOTE: This method is called from within transaction callbacks where mu is already held.
// PROFILE is intentionally hardcoded: this path serves EXPLAIN ANALYZE for DML,
// which requires the query plan regardless of CLI_QUERY_MODE.
func (tm *TransactionManager) runQueryWithStatsOnTransaction(ctx context.Context, tx transaction, stmt spanner.Statement, implicit bool) *spanner.RowIterator {
	opts := tm.freezeQueryOptionsLocked(sppb.ExecuteSqlRequest_PROFILE.Enum())
	opts.LastStatement = implicit
	// Iterator outlives this helper; parent ctx + owner deadline bound it.
	ctx, _ = tm.armAndBindDeadlineLocked(ctx)
	return tx.QueryWithOptions(ctx, stmt, opts)
}

// runAnalyzeQueryOnTransaction executes an analyze query on the given transaction
// This is a helper function to be used within transaction closures to avoid direct tc access
// NOTE: This method is called from within transaction callbacks where mu is already held.
func (tm *TransactionManager) runAnalyzeQueryOnTransaction(ctx context.Context, tx transaction, stmt spanner.Statement) (*sppb.QueryPlan, *sppb.ResultSetMetadata, error) {
	mode := sppb.ExecuteSqlRequest_PLAN
	opts := spanner.QueryOptions{
		Mode:     &mode,
		Priority: tm.currentPriorityLocked(),
	}
	if opts.Options == nil {
		opts.Options = &sppb.ExecuteSqlRequest_QueryOptions{}
	}
	ctx, cancelDeadline := tm.armAndBindDeadlineLocked(ctx)
	defer cancelDeadline()
	iter := tx.QueryWithOptions(ctx, stmt, opts)
	_, _, metadata, plan, err := consumeRowIterDiscard(iter)
	return plan, metadata, annotateTransactionTimeout(err, tm.tc)
}

// runUpdateOnTransaction executes an update statement on a transaction.
// mode is the ExecuteSql QueryMode sent on the wire and frozen for replay:
// ordinary DML passes effectiveQueryMode(CLI_QUERY_MODE); EXPLAIN ANALYZE
// DML passes PROFILE so the query plan is requested even when CLI_QUERY_MODE
// is WITH_STATS.
// NOTE: This method is always called from within withReadWriteTransactionContext,
// so the mu is already held. We must use the locked versions of methods
// to avoid deadlock.
//
// CRITICAL: This method is part of a callback chain where mu is already held:
//
//	RunInNewOrExistRwTx -> withReadWriteTransactionContext -> withTransactionLocked -> callback -> runUpdateOnTransaction
//
// Using non-locked versions of methods like TransactionAttrsWithLock() or currentPriorityWithLock()
// here will cause a deadlock. Always use the *Locked variants.
func (tm *TransactionManager) runUpdateOnTransaction(ctx context.Context, tx *spanner.ReadWriteStmtBasedTransaction, stmt spanner.Statement, implicit bool, mode sppb.ExecuteSqlRequest_QueryMode) (*UpdateResult, error) {
	opts := tm.freezeQueryOptionsLocked(mode.Enum())
	opts.LastStatement = implicit

	capture, err := tm.startOwnerSQLCaptureLocked(stmt, opts, true)
	if err != nil {
		return nil, admitError(err)
	}

	ctx, cancelDeadline := tm.armAndBindDeadlineLocked(ctx)
	defer cancelDeadline()

	// Capture the raw typed THEN RETURN rows (identity transform); display
	// formatting is deferred to renderDMLReturnedRows so the value types are
	// preserved for the active CLI_FORMAT (issue #738 PR2).
	rows, stats, count, metadata, plan, err := consumeRowIterCollectObserving(
		tx.QueryWithOptions(ctx, stmt, opts),
		func(r *spanner.Row) (*spanner.Row, error) { return r, nil },
		capture.receipt(),
	)
	err = annotateTransactionTimeout(err, tm.tc)
	if err2 := tm.finishDMLCaptureLocked(capture, count, err); err == nil {
		err = err2
	}
	if err != nil {
		return nil, err
	}

	return &UpdateResult{
		Rows:     rows,
		Stats:    stats,
		Count:    count,
		Metadata: metadata,
		Plan:     plan,
		capture:  capture,
	}, nil
}

// RunQueryWithStats executes a statement with stats either on the running transaction or on the temporal read-only transaction.
// It returns row iterator and read-only transaction if the statement was executed on the read-only transaction.
// The mode must be a QueryMode that returns execution statistics: PROFILE,
// WITH_STATS, or WITH_PLAN_AND_STATS. Callers that need the query plan
// (e.g. EXPLAIN ANALYZE) must pass PROFILE; regular execution should pass
// effectiveQueryMode() so a user-specified CLI_QUERY_MODE is respected.
// An error is returned when no database connection is available; this should not
// happen if DetachedCompatible interface validation is working correctly.
func (tm *TransactionManager) RunQueryWithStats(ctx context.Context, stmt spanner.Statement, implicit bool, mode sppb.ExecuteSqlRequest_QueryMode) (*spanner.RowIterator, *spanner.ReadOnlyTransaction, error) {
	iter, roTxn, _, err := tm.runQueryWithStatsAndCapture(ctx, stmt, implicit, mode)
	return iter, roTxn, err
}

func (tm *TransactionManager) runQueryWithStatsAndCapture(ctx context.Context, stmt spanner.Statement, implicit bool, mode sppb.ExecuteSqlRequest_QueryMode) (*spanner.RowIterator, *spanner.ReadOnlyTransaction, *captureToken, error) {
	// Validate that we have a database client for query operations
	if err := tm.ValidateDatabaseOperation(); err != nil {
		return nil, nil, nil, err
	}

	opts, prepared := tm.sqlQueryOptionsForRun(mode, implicit)
	if prepared {
		return tm.dispatchQueryWithOptions(ctx, stmt, opts)
	}
	iter, roTxn, tok, err := tm.runQueryWithOptions(ctx, stmt, opts)
	return iter, roTxn, tok, err
}

// RunSingleUseQueryWithStats executes a statement in a single-use read-only
// transaction even when the session has an active explicit transaction. It
// preserves the query options and one-shot request-tag behavior of ordinary
// query execution.
func (tm *TransactionManager) RunSingleUseQueryWithStats(ctx context.Context, stmt spanner.Statement, mode sppb.ExecuteSqlRequest_QueryMode) (*spanner.RowIterator, *spanner.ReadOnlyTransaction, error) {
	if err := tm.ValidateDatabaseOperation(); err != nil {
		return nil, nil, err
	}

	opts, prepared := tm.sqlQueryOptionsForRun(mode, false)
	if !prepared {
		tm.prepareQueryOptions(&opts)
	}
	iter, roTxn := tm.runSingleUseQuery(ctx, stmt, opts)
	return iter, roTxn, nil
}

// RunQuery executes a statement either on the running transaction or on the temporal read-only transaction.
// It returns row iterator and read-only transaction if the statement was executed on the read-only transaction.
// An error is returned when no database connection is available; this should not
// happen if DetachedCompatible interface validation is working correctly.
func (tm *TransactionManager) RunQuery(ctx context.Context, stmt spanner.Statement) (*spanner.RowIterator, *spanner.ReadOnlyTransaction, error) {
	// Validate that we have a database client for query operations
	if err := tm.ValidateDatabaseOperation(); err != nil {
		return nil, nil, err
	}

	opts := tm.buildQueryOptions(nil)
	iter, roTxn, _, err := tm.runQueryWithOptions(ctx, stmt, opts)
	return iter, roTxn, err
}

// RunAnalyzeQuery analyzes a statement either on the running transaction or on the temporal read-only transaction.
func (tm *TransactionManager) RunAnalyzeQuery(ctx context.Context, stmt spanner.Statement) (*sppb.QueryPlan, *sppb.ResultSetMetadata, error) {
	_, err := tm.DetermineTransaction(ctx)
	if err != nil {
		return nil, nil, err
	}

	mode := sppb.ExecuteSqlRequest_PLAN
	opts := spanner.QueryOptions{
		Mode:     &mode,
		Priority: tm.currentPriorityWithLock(),
	}
	iter, _, tok, err := tm.runQueryWithOptions(ctx, stmt, opts)
	if err != nil {
		_ = tm.finishQueryCapture(tok, err)
		return nil, nil, tm.applyOwnerQueryFailure(ctx, tok, err, true)
	}

	_, _, metadata, plan, err := consumeRowIterDiscard(iter)
	if capErr := tm.finishQueryCapture(tok, err); err == nil {
		err = capErr
	}
	if err != nil {
		return nil, nil, tm.applyOwnerQueryFailure(ctx, tok, err, true)
	}
	return plan, metadata, nil
}

func (tm *TransactionManager) runQueryWithOptions(ctx context.Context, stmt spanner.Statement, opts spanner.QueryOptions) (*spanner.RowIterator, *spanner.ReadOnlyTransaction, *captureToken, error) {
	// Prepare query options
	tm.prepareQueryOptions(&opts)
	return tm.dispatchQueryWithOptions(ctx, stmt, opts)
}

func (tm *TransactionManager) dispatchQueryWithOptions(ctx context.Context, stmt spanner.Statement, opts spanner.QueryOptions) (*spanner.RowIterator, *spanner.ReadOnlyTransaction, *captureToken, error) {
	// Try to execute in existing transaction first
	iter, txn, tok, err := tm.tryQueryInTransaction(ctx, stmt, opts)
	if err != nil {
		return nil, nil, nil, err
	}
	if iter != nil {
		return iter, txn, tok, nil
	}

	// Fall back to single-use transaction
	iter, txn = tm.runSingleUseQuery(ctx, stmt, opts)
	return iter, txn, nil, nil
}

// prepareQueryOptions sets up the query options with system variables
func (tm *TransactionManager) prepareQueryOptions(opts *spanner.QueryOptions) {
	if opts.Options == nil {
		opts.Options = &sppb.ExecuteSqlRequest_QueryOptions{}
	}

	opts.Options.OptimizerVersion = tm.sysVars.Query.OptimizerVersion
	opts.Options.OptimizerStatisticsPackage = tm.sysVars.Query.OptimizerStatisticsPackage
	opts.RequestTag = tm.sysVars.Transaction.RequestTag

	// Reset STATEMENT_TAG
	tm.sysVars.Transaction.RequestTag = ""
}

// tryQueryInTransaction attempts to execute a query within an existing transaction
// Returns (nil, nil, nil) if no active transaction
func (tm *TransactionManager) tryQueryInTransaction(ctx context.Context, stmt spanner.Statement, opts spanner.QueryOptions) (*spanner.RowIterator, *spanner.ReadOnlyTransaction, *captureToken, error) {
	// Hold the lock for the entire operation to ensure atomicity.
	// Performance impact: The single-lock approach adds minimal overhead for a CLI tool
	// where queries are user-initiated and not high-frequency. The correctness guarantee
	// (preventing transaction context changes mid-operation) outweighs the negligible
	// performance cost.
	tm.mu.Lock()
	defer tm.mu.Unlock()

	// Check if we're in an active transaction
	if tm.tc == nil || (tm.tc.attrs.mode != transactionModeReadWrite && tm.tc.attrs.mode != transactionModeReadOnly) {
		return nil, nil, nil, nil
	}
	if err := tm.rejectIfRecoveringLocked(); err != nil {
		return nil, nil, nil, err
	}

	// Validate transaction state
	if tm.tc.txn == nil {
		// This shouldn't happen - log the error and return a stopped iterator
		mode := tm.tc.attrs.mode
		err := fmt.Errorf("internal error: %s transaction context exists but txn is nil", mode)
		slog.Error("INTERNAL ERROR", "error", err)
		return newStoppedIterator(), nil, nil, nil
	}

	tok, err := tm.startOwnerSQLCaptureLocked(stmt, opts, false)
	if err != nil {
		return nil, nil, nil, err
	}

	// Apply read-write specific settings
	if tm.tc.attrs.mode == transactionModeReadWrite {
		// Directed reads are a preference for supported RO operations. Do not
		// stamp RW SELECT/PLAN. Heartbeat builds its own QueryOptions with only
		// Priority and RequestTag and never received the historical RW copy.
		opts.DirectedReadOptions = nil
		tm.tc.EnableHeartbeat()
	} else {
		opts.DirectedReadOptions = tm.sysVars.Query.DirectedRead
	}

	// Iterator outlives this helper; parent ctx + owner deadline bound it.
	ctx, _ = tm.armAndBindDeadlineLocked(ctx)

	// Execute query on the transaction
	iter := tm.tc.txn.QueryWithOptions(ctx, stmt, opts)
	tm.markUserWorkLocked()

	// For read-only transactions, return the transaction for timestamp access
	if tm.tc.attrs.mode == transactionModeReadOnly {
		roTxn, ok := tm.tc.txn.(*spanner.ReadOnlyTransaction)
		if !ok {
			// This shouldn't happen - log the error and return a stopped iterator
			err := fmt.Errorf("internal error: transaction is not a ReadOnlyTransaction (got %T)", tm.tc.txn)
			slog.Error("INTERNAL ERROR", "error", err)
			return newStoppedIterator(), nil, tok, nil
		}
		return iter, roTxn, tok, nil
	}

	// For read-write transactions, return nil as the second value
	return iter, nil, tok, nil
}

// runSingleUseQuery executes a query in a single-use read-only transaction
func (tm *TransactionManager) runSingleUseQuery(ctx context.Context, stmt spanner.Statement, opts spanner.QueryOptions) (*spanner.RowIterator, *spanner.ReadOnlyTransaction) {
	if tm.client == nil {
		// This is a programming error - log the error and return a stopped iterator
		err := fmt.Errorf("internal error: runQueryWithOptions called with nil client despite validations (statement: %v)",
			stmt.SQL)
		slog.Error("INTERNAL ERROR", "error", err)
		return newStoppedIterator(), nil
	}

	txn := tm.client.Single()
	if tm.sysVars.Query.ReadOnlyStaleness != nil {
		txn = txn.WithTimestampBound(*tm.sysVars.Query.ReadOnlyStaleness)
	}
	opts.DirectedReadOptions = tm.sysVars.Query.DirectedRead
	return txn.QueryWithOptions(ctx, stmt, opts), txn
}

// queryOptionsLocked returns query options without locking.
// Caller must hold tm.mu.
//
// This method exists to prevent deadlocks when accessing query options within
// callbacks that are invoked while mu is already held.
// See transactionAttrsLocked for detailed explanation of the deadlock scenario.
func (tm *TransactionManager) queryOptionsLocked(mode *sppb.ExecuteSqlRequest_QueryMode) spanner.QueryOptions {
	return spanner.QueryOptions{
		Mode:       mode,
		Priority:   tm.currentPriorityLocked(),
		RequestTag: tm.sysVars.Transaction.RequestTag,
		Options: &sppb.ExecuteSqlRequest_QueryOptions{
			OptimizerVersion:           tm.sysVars.Query.OptimizerVersion,
			OptimizerStatisticsPackage: tm.sysVars.Query.OptimizerStatisticsPackage,
		},
	}
}

func (tm *TransactionManager) currentPriorityWithLock() sppb.RequestOptions_Priority {
	attrs := tm.TransactionAttrsWithLock()
	if attrs.mode != transactionModeUndetermined && attrs.mode != "" {
		return attrs.priority
	}
	return tm.sysVars.Query.RPCPriority
}

// currentPriorityLocked returns the current priority without locking.
// Caller must hold tm.mu.
//
// This method exists to prevent deadlocks when accessing priority within
// callbacks that are invoked while mu is already held.
// See transactionAttrsLocked for detailed explanation of the deadlock scenario.
func (tm *TransactionManager) currentPriorityLocked() sppb.RequestOptions_Priority {
	attrs := tm.transactionAttrsLocked()
	if attrs.mode != transactionModeUndetermined && attrs.mode != "" {
		return attrs.priority
	}
	return tm.sysVars.Query.RPCPriority
}

func (tm *TransactionManager) buildQueryOptions(mode *sppb.ExecuteSqlRequest_QueryMode) spanner.QueryOptions {
	opts := spanner.QueryOptions{
		Mode:       mode,
		Priority:   tm.currentPriorityWithLock(),
		RequestTag: tm.sysVars.Transaction.RequestTag,
		Options: &sppb.ExecuteSqlRequest_QueryOptions{
			OptimizerVersion:           tm.sysVars.Query.OptimizerVersion,
			OptimizerStatisticsPackage: tm.sysVars.Query.OptimizerStatisticsPackage,
		},
	}
	return opts
}

// startHeartbeat starts heartbeat for read-write transaction.
//
// If no reads or DMLs happen within 10 seconds, the rw-transaction is considered idle at Cloud Spanner server.
// This "SELECT 1" query prevents the transaction from being considered idle.
// cf. https://godoc.org/cloud.google.com/go/spanner#hdr-Idle_transactions
//
// We send an actual heartbeat only if the read-write transaction is active and
// at least one user-initialized SQL query has been executed on the transaction.
// Background: https://github.com/cloudspannerecosystem/spanner-cli/issues/100
func (tm *TransactionManager) startHeartbeat(ctx context.Context, owner *transactionContext, startedAttempt uint64) {
	ticks, stop := tm.heartbeatTickSource()
	defer stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			// Get transaction attributes safely without holding mutex to avoid contention.
			// This is critical for performance: the heartbeat runs every 5 seconds, and
			// acquiring the mutex each time was causing test timeouts in parallel tests.
			attrs := tm.TransactionAttrsWithLock()

			// Check for invalid states and exit if detected
			if attrs.mode == transactionModeUndetermined || attrs.mode == "" {
				slog.Debug("heartbeat: no active transaction, exiting goroutine")
				return
			}

			// Only send heartbeat if we have an active read-write transaction with heartbeat enabled
			if attrs.mode == transactionModeReadWrite && attrs.sendHeartbeat {
				if hook := tm.heartbeatBeforeAcquire; hook != nil {
					hook()
				}
				// Compare the originating owner with tm.tc under the same lock
				// used to access the transaction. A delayed tick after A ends
				// must exit rather than issue SELECT 1 on replacement owner B.
				// startedAttempt is captured in EnableHeartbeat before go so a
				// delayed startup cannot observe a later ROLLBACK TO attempt.
				err := tm.withReadWriteTransactionContext(func(txn *spanner.ReadWriteStmtBasedTransaction, tc *transactionContext) error {
					if ctx.Err() != nil || tc != owner || tc.replacing || tc.attempt != startedAttempt || tc.keepAliveDisabled {
						return errHeartbeatOwnerReplaced
					}
					// Always use LOW priority for heartbeat to avoid interfering with real work
					err := heartbeat(txn, sppb.RequestOptions_PRIORITY_LOW)
					if err != nil {
						slog.Error("heartbeat error", "err", err)
					}
					return nil
				})
				if hook := tm.heartbeatAfterAttempt; hook != nil {
					hook()
				}

				// If we couldn't access the original owner, it was cleared or replaced.
				if errors.Is(err, ErrNotInReadWriteTransaction) || errors.Is(err, errHeartbeatOwnerReplaced) {
					slog.Debug("heartbeat: transaction no longer active, exiting goroutine")
					return
				}
			}
		}
	}
}

func (tm *TransactionManager) heartbeatTickSource() (<-chan time.Time, func()) {
	if tm.heartbeatTicks != nil {
		return tm.heartbeatTicks, func() {}
	}
	interval := time.NewTicker(5 * time.Second)
	return interval.C, interval.Stop
}

// heartbeat sends a keepalive query on a read-write transaction.
func heartbeat(txn *spanner.ReadWriteStmtBasedTransaction, priority sppb.RequestOptions_Priority) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	iter := txn.QueryWithOptions(ctx, spanner.NewStatement("SELECT 1"), spanner.QueryOptions{
		Priority:   priority,
		RequestTag: "spanner_mycli_heartbeat",
	})
	defer iter.Stop()
	_, err := iter.Next()
	return err
}

// RunInNewOrExistRwTxLocked is a helper function for DML execution.
// It executes a function in the current RW transaction or an implicit RW transaction.
// If there is an error, the transaction will be rolled back.
// Caller must hold tm.mu.
func (tm *TransactionManager) RunInNewOrExistRwTxLocked(ctx context.Context,
	f func(tx *spanner.ReadWriteStmtBasedTransaction, implicit bool) (affected int64, plan *sppb.QueryPlan, metadata *sppb.ResultSetMetadata, err error),
) (*DMLResult, error) {
	result, _, err := tm.runInNewOrExistRwTxLocked(ctx, f, implicitAbortRetryIfEnabled)
	return result, err
}

func (tm *TransactionManager) runInNewOrExistRwTxLocked(ctx context.Context,
	f func(tx *spanner.ReadWriteStmtBasedTransaction, implicit bool) (affected int64, plan *sppb.QueryPlan, metadata *sppb.ResultSetMetadata, err error),
	policy implicitAbortRetryPolicy,
) (*DMLResult, rwTxAttemptInfo, error) {
	var info rwTxAttemptInfo
	tm.frozenQueryOpts = nil
	defer func() { tm.frozenQueryOpts = nil }()

	// Determine transaction type (this may start a transaction)
	_, err := tm.DetermineTransactionLocked(ctx)
	if err != nil {
		return nil, info, err
	}
	if err := tm.rejectIfRecoveringLocked(); err != nil {
		return nil, info, err
	}

	// Check transaction state (no lock needed, we already hold it)
	attrs := tm.transactionAttrsLocked()
	mode := attrs.mode
	isActive := mode != transactionModeUndetermined && mode != ""
	var implicitRWTx bool

	if !isActive || mode != transactionModeReadWrite {
		// Start implicit transaction
		// Note: isolation level is not session level property so it is left as unspecified
		priority := tm.currentPriorityLocked()
		if err := tm.BeginReadWriteTransactionLocked(ctx, sppb.TransactionOptions_ISOLATION_LEVEL_UNSPECIFIED, priority); err != nil {
			return nil, info, err
		}
		implicitRWTx = true
	}

	// Now we have a read-write transaction
	if tm.tc == nil || tm.tc.txn == nil {
		return nil, info, ErrNotInReadWriteTransaction
	}

	owner := tm.tc
	if owner != nil {
		info.deadline = owner.deadline
	}

	maxAttempts := 1
	if implicitRWTx && policy == implicitAbortRetryIfEnabled && owner != nil && owner.retryAborts {
		maxAttempts = maxImplicitAbortAttempts
	}

	for attempt := 1; ; attempt++ {
		result, info, err := tm.executeRwTxAttemptLocked(ctx, f, implicitRWTx, owner, policy)
		if err == nil {
			return result, info, nil
		}
		if implicitRWTx {
			if !shouldRetryImplicitAbort(err, implicitRWTx, policy, owner, attempt, maxAttempts) {
				if owner != nil && tm.tc == owner && isAbortedErr(err) && !isAdmissionError(err) {
					return nil, info, tm.finalizeImplicitAbortLocked(ctx, info, err)
				}
				return nil, info, err
			}
			if remaining, unlimited := tm.abortWaitBudget(ctx); !unlimited && remaining <= 0 {
				return tm.stopImplicitAbortForDeadlineLocked(ctx, owner, info)
			}
			if recErr := tm.reconstructImplicitPhysicalLocked(ctx); recErr != nil {
				return nil, info, recErr
			}
			remaining, unlimited := tm.abortWaitBudget(ctx)
			if !unlimited && remaining <= 0 {
				return tm.stopImplicitAbortForDeadlineLocked(ctx, owner, info)
			}
			delay := clampAbortRetryDelay(abortRetryDelay(err), remaining, unlimited)
			waitCtx, waitCancel := tm.bindDeadlineLocked(ctx)
			tm.mu.Unlock()
			waitErr := tm.waitAbortRetry(waitCtx, delay)
			waitCancel()
			tm.mu.Lock()
			if waitErr != nil {
				if tm.tc == owner {
					tm.retireTransactionContextLocked()
				}
				return nil, info, abortDeadlineCause(ctx, owner, tm.now(), waitErr)
			}
			if ownerDeadlineExhausted(owner, tm.now()) {
				return tm.stopImplicitAbortForDeadlineLocked(ctx, owner, info)
			}
			if tm.tc != owner || owner.txn == nil {
				if tm.tc == owner {
					tm.retireTransactionContextLocked()
				}
				return nil, info, errImplicitAbortRetryLostOwner
			}
			if owner != nil {
				info.deadline = owner.deadline
			}
			continue
		}
		if policy == implicitAbortRetryIfEnabled {
			if recovered, recErr := tm.recoverExplicitAbortLocked(ctx, err, false); recovered {
				if owner != nil {
					info.deadline = owner.deadline
				}
				continue
			} else if recErr != err {
				err = recErr
			}
		}
		return nil, info, err
	}
}

func (tm *TransactionManager) executeRwTxAttemptLocked(ctx context.Context,
	f func(tx *spanner.ReadWriteStmtBasedTransaction, implicit bool) (affected int64, plan *sppb.QueryPlan, metadata *sppb.ResultSetMetadata, err error),
	implicitRWTx bool,
	owner *transactionContext,
	policy implicitAbortRetryPolicy,
) (*DMLResult, rwTxAttemptInfo, error) {
	var info rwTxAttemptInfo
	if owner != nil {
		info.deadline = owner.deadline
	}
	if tm.tc == nil || tm.tc.txn == nil {
		return nil, info, ErrNotInReadWriteTransaction
	}
	txn, ok := tm.tc.txn.(*spanner.ReadWriteStmtBasedTransaction)
	if !ok {
		return nil, info, ErrNotInReadWriteTransaction
	}
	if owner == nil {
		return nil, info, ErrNotInReadWriteTransaction
	}

	ctx, cancelDeadline := tm.armAndBindDeadlineLocked(ctx)
	defer cancelDeadline()

	owner.idleHold++
	affected, plan, metadata, err := f(txn, implicitRWTx)
	if owner.idleHold > 0 {
		owner.idleHold--
	}
	if !isAdmissionError(err) {
		tm.markUserWorkLocked()
	}
	err = annotateTransactionTimeout(err, owner)

	// Enable heartbeat after any operation (success or failure)
	// Even failed operations start the abort countdown
	// BUT: Don't enable heartbeat for implicit transactions since they commit immediately
	if !implicitRWTx && tm.tc != nil {
		tm.tc.EnableHeartbeat()
	}

	if err != nil {
		info.phase = dmlAttemptPhaseUserSQL
		if isAdmissionError(err) {
			return nil, info, err
		}
		if isAbortedErr(err) && shouldDeferAbortOwnerFailure(implicitRWTx, policy, owner) {
			return nil, info, err
		}
		err = tm.handleOwnerFailureLocked(ctx, err)
		if tm.tc != nil {
			tm.noteIdleUserWorkLocked(true)
		}
		return nil, info, wrapAbortedIfNeeded(err)
	}
	if !implicitRWTx && tm.tc != nil {
		tm.noteIdleUserWorkLocked(true)
	}

	result := &DMLResult{
		Affected: affected,
		Plan:     plan,
		Metadata: metadata,
	}

	if !implicitRWTx {
		return result, info, nil
	}

	// Commit is a distinct phase. Fallback must never treat a Commit
	// failure as SQL-phase proof, even when Help metadata matches.
	info.phase = dmlAttemptPhaseCommit
	resp, err, attempted := tm.commitReadWritePhysicalLocked(ctx)
	if err != nil {
		if isAbortedErr(err) && shouldDeferAbortOwnerFailure(implicitRWTx, policy, owner) {
			return nil, info, err
		}
		if attempted && tm.tc != nil {
			tm.retireTransactionContextLocked()
		}
		return nil, info, err
	}
	if tm.tc != nil {
		tm.retireTransactionContextLocked()
	}
	result.CommitResponse = resp
	return result, info, nil
}

// RunInNewOrExistRwTx is a helper function for DML execution.
// It executes a function in the current RW transaction or an implicit RW transaction.
// If there is an error, the transaction will be rolled back.
func (tm *TransactionManager) RunInNewOrExistRwTx(ctx context.Context,
	f func(tx *spanner.ReadWriteStmtBasedTransaction, implicit bool) (affected int64, plan *sppb.QueryPlan, metadata *sppb.ResultSetMetadata, err error),
) (*DMLResult, error) {
	result, _, err := tm.runInNewOrExistRwTx(ctx, f)
	return result, err
}

func (tm *TransactionManager) runInNewOrExistRwTx(ctx context.Context,
	f func(tx *spanner.ReadWriteStmtBasedTransaction, implicit bool) (affected int64, plan *sppb.QueryPlan, metadata *sppb.ResultSetMetadata, err error),
) (*DMLResult, rwTxAttemptInfo, error) {
	return tm.runInNewOrExistRwTxPolicy(ctx, f, implicitAbortRetryIfEnabled)
}

func (tm *TransactionManager) runInNewOrExistRwTxPolicy(ctx context.Context,
	f func(tx *spanner.ReadWriteStmtBasedTransaction, implicit bool) (affected int64, plan *sppb.QueryPlan, metadata *sppb.ResultSetMetadata, err error),
	policy implicitAbortRetryPolicy,
) (*DMLResult, rwTxAttemptInfo, error) {
	for {
		tm.syncExpiredOwnerRestore()
		tm.mu.Lock()
		if tm.expirePendingBlocksLocked() || tm.pendingRestoreBlocksNewOwnerLocked() {
			tm.mu.Unlock()
			continue
		}
		result, info, err := tm.runInNewOrExistRwTxLocked(ctx, f, policy)
		tm.mu.Unlock()
		return result, info, err
	}
}

// RunPartitionQuery runs a partition query.
func (tm *TransactionManager) RunPartitionQuery(ctx context.Context, stmt spanner.Statement) ([]*spanner.Partition, *spanner.BatchReadOnlyTransaction, error) {
	tb := lo.FromPtrOr(tm.sysVars.Query.ReadOnlyStaleness, spanner.StrongRead())

	batchROTx, err := tm.client.BatchReadOnlyTransaction(ctx, tb)
	if err != nil {
		return nil, nil, err
	}

	partitions, err := batchROTx.PartitionQueryWithOptions(ctx, stmt, spanner.PartitionOptions{
		MaxPartitions: tm.sysVars.Query.MaxPartitions,
	}, spanner.QueryOptions{
		DataBoostEnabled:    tm.sysVars.Query.DataBoostEnabled,
		Priority:            tm.sysVars.Query.RPCPriority,
		DirectedReadOptions: tm.sysVars.Query.DirectedRead,
	})
	if err != nil {
		batchROTx.Cleanup(ctx)
		batchROTx.Close()
		return nil, nil, fmt.Errorf("query can't be a partition query: %w", err)
	}
	return partitions, batchROTx, nil
}
