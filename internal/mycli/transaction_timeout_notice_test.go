package mycli

import (
	"bytes"
	"errors"
	"testing"
)

// expireExplicitTransaction starts an explicit read/write transaction with a
// 1s TRANSACTION_TIMEOUT, writes once, and waits for the deadline watcher to
// retire the owner between commands (#1061).
func expireExplicitTransaction(t *testing.T, h *heartbeatHarness, session *Session) *Cli {
	t.Helper()
	cli := &Cli{SessionHandler: NewSessionHandler(session), SystemVariables: session.systemVariables}
	mustExec(t, t.Context(), session, "SET TRANSACTION_TIMEOUT = '1s'")
	mustExec(t, t.Context(), session, "BEGIN")
	owner := requireOwner(t, h.tm)
	expired := make(chan struct{})
	h.tm.timeoutAfterExpire = func(got *transactionContext) {
		if got == owner {
			close(expired)
		}
	}
	const firstSQL = "UPDATE T SET v = 1 WHERE id = 1"
	mustExec(t, t.Context(), session, firstSQL)
	if h.server.txnIDForSQL(firstSQL) == "" || len(h.server.commitIDs()) != 0 {
		t.Fatal("setup did not leave an uncommitted explicit write")
	}
	waitChan(t, expired, "transaction deadline watcher")
	if txnContext(h.tm) != nil {
		t.Fatal("expired owner was not retired")
	}
	return cli
}

func runCLI(t *testing.T, cli *Cli, sql string) error {
	t.Helper()
	stmt, err := BuildStatement(sql)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	_, err = cli.executeStatement(t.Context(), stmt, false, sql, &output)
	return err
}

func TestTransactionTimeoutBetweenStatementsIsReported(t *testing.T) {
	t.Parallel()
	for _, nextSQL := range []string{"COMMIT", "UPDATE T SET v = 2 WHERE id = 2", "SELECT 1"} {
		t.Run(nextSQL, func(t *testing.T) {
			t.Parallel()
			h := newHeartbeatHarness(t)
			session := sessionForTM(t, h.tm)
			h.attachSessionClient(session)
			cli := expireExplicitTransaction(t, h, session)

			err := runCLI(t, cli, nextSQL)
			if !errors.Is(err, errTransactionTimeout) {
				t.Fatalf("%s after expiry: error=%v, want TRANSACTION_TIMEOUT exceeded", nextSQL, err)
			}
			if got := h.server.commitIDs(); len(got) != 0 {
				t.Fatalf("%s after expiry committed %v", nextSQL, got)
			}
			if got := h.server.rollbackIDs(); len(got) != 1 || got[0] != "hb-txn-1" {
				t.Fatalf("expired transaction rollbacks = %v, want [hb-txn-1]", got)
			}

			// The notice is one-shot: the following command runs normally.
			if err := runCLI(t, cli, "SELECT 1"); err != nil {
				t.Fatalf("notice leaked to a later command: %v", err)
			}
		})
	}
}

func TestTransactionTimeoutNoticeSurvivesClientOnlyCommand(t *testing.T) {
	t.Parallel()
	h := newHeartbeatHarness(t)
	session := sessionForTM(t, h.tm)
	h.attachSessionClient(session)
	cli := expireExplicitTransaction(t, h, session)

	if err := runCLI(t, cli, "SET CLI_VERBOSE = TRUE"); err != nil {
		t.Fatalf("client-only SET after expiry: %v", err)
	}
	err := runCLI(t, cli, "COMMIT")
	if !errors.Is(err, errTransactionTimeout) {
		t.Fatalf("COMMIT after client-only SET: error=%v, want TRANSACTION_TIMEOUT exceeded", err)
	}
	if got := h.server.commitIDs(); len(got) != 0 {
		t.Fatalf("COMMIT after expiry committed %v", got)
	}
}

func TestTransactionTimeoutNoticeAckStatements(t *testing.T) {
	t.Parallel()
	for _, ackSQL := range []string{"ROLLBACK", "BEGIN"} {
		t.Run(ackSQL, func(t *testing.T) {
			t.Parallel()
			h := newHeartbeatHarness(t)
			session := sessionForTM(t, h.tm)
			h.attachSessionClient(session)
			cli := expireExplicitTransaction(t, h, session)

			if err := runCLI(t, cli, ackSQL); err != nil {
				t.Fatalf("%s after expiry: %v", ackSQL, err)
			}
			if ackSQL == "BEGIN" {
				if txnContext(h.tm) == nil {
					t.Fatal("BEGIN after expiry did not start a new transaction")
				}
				mustExec(t, t.Context(), session, "ROLLBACK")
			}
			if err := runCLI(t, cli, "SELECT 1"); err != nil {
				t.Fatalf("SELECT after %s acknowledgement: %v", ackSQL, err)
			}
			if got := h.server.commitIDs(); len(got) != 0 {
				t.Fatalf("expired transaction was committed: %v", got)
			}
		})
	}
}

func TestTransactionTimeoutNoTimeoutCommitControl(t *testing.T) {
	t.Parallel()
	h := newHeartbeatHarness(t)
	session := sessionForTM(t, h.tm)
	h.attachSessionClient(session)
	cli := &Cli{SessionHandler: NewSessionHandler(session), SystemVariables: session.systemVariables}
	mustExec(t, t.Context(), session, "BEGIN")
	const firstSQL = "UPDATE T SET v = 1 WHERE id = 1"
	mustExec(t, t.Context(), session, firstSQL)
	firstTxn := h.server.txnIDForSQL(firstSQL)
	if err := runCLI(t, cli, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if got := h.server.commitIDs(); len(got) != 1 || got[0] != firstTxn {
		t.Fatalf("control commits = %v, want [%s]", got, firstTxn)
	}
	// COMMIT without a transaction and without a pending notice stays a no-op.
	if err := runCLI(t, cli, "COMMIT"); err != nil {
		t.Fatalf("COMMIT without transaction: %v", err)
	}
}
