package startslots

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/db"
	"github.com/brymartinez/foreman/internal/hostlock"
	"github.com/brymartinez/foreman/internal/store"
	"github.com/brymartinez/foreman/internal/task"
)

func openSlots(t *testing.T, path string) SQLite {
	t.Helper()
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return SQLite{DB: d}
}

func testKey(number int) task.Key { return task.Key{Repo: "acme/app", Number: number} }

func reserve(t *testing.T, slots SQLite, key task.Key, limit int) func() {
	t.Helper()
	slot, err := slots.Acquire(context.Background(), key, limit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slot.Release() })
	return slot.Release
}

func requireFull(t *testing.T, slots SQLite, limit int) {
	t.Helper()
	slot, err := slots.Acquire(context.Background(), testKey(99), limit)
	if slot != nil {
		slot.Release()
	}
	if !errors.Is(err, app.ErrNoSlot) || slot != nil {
		t.Fatalf("admission = %v, %v, want ErrNoSlot", slot != nil, err)
	}
}

type slotProcess struct {
	cmd   *exec.Cmd
	in    io.WriteCloser
	lines *bufio.Scanner
}

func startSlotProcess(t *testing.T, path string, number, limit int) *slotProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSlotProcess$")
	cmd.Env = append(os.Environ(), "FOREMAN_SLOT_HELPER=1", "FOREMAN_SLOT_DB="+path,
		"FOREMAN_SLOT_KEY="+strconv.Itoa(number), "FOREMAN_SLOT_LIMIT="+strconv.Itoa(limit))
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	defer writer.Close()
	cmd.Stdout, cmd.Stderr = writer, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if err := out.SetReadDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	p := &slotProcess{cmd: cmd, in: in, lines: bufio.NewScanner(out)}
	p.expect(t, "ready")
	return p
}

func (p *slotProcess) send(t *testing.T, value string) {
	t.Helper()
	if _, err := fmt.Fprintln(p.in, value); err != nil {
		t.Fatal(err)
	}
}

func (p *slotProcess) read(t *testing.T) string {
	t.Helper()
	if !p.lines.Scan() {
		t.Fatalf("helper %d: no acknowledgment (%v)", p.cmd.Process.Pid, p.lines.Err())
	}
	return p.lines.Text()
}

func (p *slotProcess) expect(t *testing.T, want string) {
	t.Helper()
	if got := p.read(t); got != want {
		t.Fatalf("helper %d: got %q, want %q", p.cmd.Process.Pid, got, want)
	}
}

func (p *slotProcess) stop(t *testing.T) {
	t.Helper()
	p.send(t, "release")
	if err := p.cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestSlotProcess(t *testing.T) {
	if os.Getenv("FOREMAN_SLOT_HELPER") != "1" {
		return
	}
	slots := openSlots(t, os.Getenv("FOREMAN_SLOT_DB"))
	number, err := strconv.Atoi(os.Getenv("FOREMAN_SLOT_KEY"))
	if err != nil {
		t.Fatal(err)
	}
	limit, err := strconv.Atoi(os.Getenv("FOREMAN_SLOT_LIMIT"))
	if err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(os.Stdin)
	fmt.Println("ready")
	if !lines.Scan() || lines.Text() != "reserve" {
		return
	}
	slot, err := slots.Acquire(context.Background(), testKey(number), limit)
	switch {
	case errors.Is(err, app.ErrNoSlot):
		fmt.Println("full")
	case err != nil:
		fmt.Println("error:", err)
	default:
		defer slot.Release()
		fmt.Println("reserved")
	}
	lines.Scan()
}

func TestReservationsCompeteAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	slots := openSlots(t, path)
	first := startSlotProcess(t, path, 1, 1)
	second := startSlotProcess(t, path, 2, 1)
	first.send(t, "reserve")
	second.send(t, "reserve")
	one, two := first.read(t), second.read(t)
	if !(one == "reserved" && two == "full" || one == "full" && two == "reserved") {
		t.Fatalf("competing decisions: %q and %q", one, two)
	}
	var n int
	if err := slots.DB.QueryRow("SELECT count(*) FROM start_reservations").Scan(&n); err != nil || n != 1 {
		t.Fatalf("reservation rows = %d, %v", n, err)
	}
	first.stop(t)
	second.stop(t)
}

func TestReservationCrashWithUnrelatedProcessAlive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	slots := openSlots(t, path)
	owner := startSlotProcess(t, path, 1, 0)
	owner.send(t, "reserve")
	owner.expect(t, "reserved")
	full := startSlotProcess(t, path, 2, 1)
	full.send(t, "reserve")
	full.expect(t, "full")
	full.stop(t)

	unrelated := startSlotProcess(t, path, 3, 1)
	if pid := unrelated.cmd.Process.Pid; pid == owner.cmd.Process.Pid || syscall.Kill(pid, 0) != nil {
		t.Fatalf("expected a distinct live process, got %d", pid)
	}
	if err := owner.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := owner.cmd.Wait(); err == nil {
		t.Fatal("owner exited without being killed")
	}
	waitForUnlocked(t, slots, "start-reservation:1")
	unrelated.send(t, "reserve")
	unrelated.expect(t, "reserved")
	expectOnlyReservation(t, slots, 1, 3)
	unrelated.stop(t)
}

func expectOnlyReservation(t *testing.T, slots SQLite, wantID int64, wantIssue int) {
	t.Helper()
	var n, issue int
	var id int64
	if err := slots.DB.QueryRow("SELECT count(*), min(id), min(number) FROM start_reservations").Scan(&n, &id, &issue); err != nil || n != 1 || id != wantID || issue != wantIssue {
		t.Fatalf("reservation rows=%d id=%d issue=%d err=%v, want one row %d for %d", n, id, issue, err, wantID, wantIssue)
	}
}

func saveSlotTask(t *testing.T, d *sql.DB, key task.Key, state task.State, launch *task.Launch) *task.Record {
	t.Helper()
	rec := &task.Record{Key: key, Identifier: key.ExternalID, Kind: task.Issue, State: state, Delegation: &task.Delegation{Launch: launch}}
	if err := (store.SQLite{DB: d}).Save(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestClaimAndReservationCountOnceAcrossProcesses(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	slots := openSlots(t, path)
	local := task.Key{Source: task.Local, ExternalID: "L-0000002A"}
	slot, err := slots.Acquire(ctx, local, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Release()
	local.Repo = "acme/app"
	if err := slot.Rekey(ctx, local); err != nil {
		t.Fatal(err)
	}
	rec := saveSlotTask(t, slots.DB, local, task.Planning, &task.Launch{Token: "claimed", PID: os.Getpid()})
	second := startSlotProcess(t, path, 2, 2)
	second.send(t, "reserve")
	second.expect(t, "reserved")
	third := startSlotProcess(t, path, 3, 2)
	third.send(t, "reserve")
	third.expect(t, "full")
	third.stop(t)
	second.stop(t)

	slot.Release()
	rec.State, rec.Delegation.Launch = task.WaitingForCI, nil
	if err := (store.SQLite{DB: slots.DB}).Save(ctx, rec); err != nil {
		t.Fatal(err)
	}
	waitForUnlocked(t, slots, "start-reservation:1")
	last := startSlotProcess(t, path, 4, 1)
	last.send(t, "reserve")
	last.expect(t, "full")
	last.stop(t)
}

// Open an independent descriptor to check the lock after release. Unlock the
// successful probe explicitly so a concurrent fork cannot delay the next open.
func waitForUnlocked(t *testing.T, slots SQLite, name string) {
	t.Helper()
	probe := openProbe(t, slots, name)
	defer probe.Close()
	deadline := time.Now().Add(time.Second)
	for {
		err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_UN); err != nil {
				t.Fatal(err)
			}
			return
		case !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR):
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s remained held after release", name)
		}
		runtime.Gosched()
	}
}

func openProbe(t *testing.T, slots SQLite, name string) *os.File {
	t.Helper()
	dir, err := hostlock.ForDB(context.Background(), slots.DB)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(string(dir), fmt.Sprintf("%x.lock", sha256.Sum256([]byte(name))))
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func TestReservationReleaseAndLogicalKeys(t *testing.T) {
	dir := t.TempDir()
	slots := openSlots(t, filepath.Join(dir, "one.db"))
	isolated := openSlots(t, filepath.Join(dir, "two.db"))
	legacy := testKey(1)
	explicit := legacy
	explicit.Source = task.GitHub
	first := reserve(t, slots, legacy, 0)
	second := reserve(t, slots, explicit, 0)
	requireFull(t, slots, 1)
	reserve(t, isolated, testKey(2), 1)
	third := reserve(t, slots, testKey(2), 2)
	requireFull(t, slots, 2)

	first()
	first()
	waitForUnlocked(t, slots, "start-reservation:1")
	requireFull(t, slots, 2)
	third()
	second()
	waitForUnlocked(t, slots, "start-reservation:2")
	waitForUnlocked(t, slots, "start-reservation:3")
	reserve(t, slots, testKey(4), 1)
	expectOnlyReservation(t, slots, 1, 4)
}

func TestReservationsCountEachActiveRowForOneLocalID(t *testing.T) {
	slots := openSlots(t, filepath.Join(t.TempDir(), "state.db"))
	local := task.Key{Source: task.Local, ExternalID: "L-0000002A"}
	reserve(t, slots, local, 0)
	local.Repo = "acme/app"
	saveSlotTask(t, slots.DB, local, task.LegacyWorking, nil)
	local.Repo = "acme/other"
	saveSlotTask(t, slots.DB, local, task.LegacyReviewing, nil)
	requireFull(t, slots, 2)
	reserve(t, slots, testKey(3), 3)
}

func TestAdmissionFailureDoesNotStartOrReportFull(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	slots := openSlots(t, path)
	if _, err := slots.DB.Exec(`CREATE TRIGGER reject_reservation BEFORE INSERT ON start_reservations
		BEGIN SELECT RAISE(ABORT, 'reject reservation'); END`); err != nil {
		t.Fatal(err)
	}
	a := app.App{Slots: slots, MaxConcurrent: 1}
	if slot, err := a.ReserveSlot(ctx, testKey(1)); slot != nil || err == nil ||
		errors.Is(err, app.ErrNoSlot) || errors.Unwrap(err) == nil || !strings.Contains(err.Error(), "reject reservation") {
		t.Fatalf("failed insert: slot=%v err=%v", slot, err)
	}
	waitForUnlocked(t, slots, "start-reservation:1")
	if _, err := slots.DB.Exec("DROP TRIGGER reject_reservation"); err != nil {
		t.Fatal(err)
	}
	reserve(t, slots, testKey(2), 1)
	expectOnlyReservation(t, slots, 1, 2)
	if err := slots.DB.Close(); err != nil {
		t.Fatal(err)
	}
	if slot, err := a.ReserveSlot(ctx, testKey(3)); slot != nil || err == nil ||
		errors.Is(err, app.ErrNoSlot) || errors.Unwrap(err) == nil || !strings.Contains(err.Error(), "database is closed") {
		t.Fatalf("closed database: slot=%v err=%v", slot, err)
	}
}

func TestReservationSkipsHeldIDWithoutRow(t *testing.T) {
	slots := openSlots(t, filepath.Join(t.TempDir(), "state.db"))
	dir, err := hostlock.ForDB(context.Background(), slots.DB)
	if err != nil {
		t.Fatal(err)
	}
	held, err := dir.Try("start-reservation:1")
	if err != nil || held == nil {
		t.Fatalf("could not hold orphan file: %v", err)
	}
	defer held.Close()
	reserve(t, slots, testKey(1), 1)
	expectOnlyReservation(t, slots, 2, 1)
	requireFull(t, slots, 1)
}

func TestReservationIgnoresConcurrentSharedProbe(t *testing.T) {
	slots := openSlots(t, filepath.Join(t.TempDir(), "state.db"))
	release := reserve(t, slots, testKey(1), 1)
	release()
	waitForUnlocked(t, slots, "start-reservation:1")
	probe := openProbe(t, slots, "start-reservation:1")
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	reserve(t, slots, testKey(2), 1)
	expectOnlyReservation(t, slots, 2, 2)
}

type blockedCheckout struct {
	app.GitHubClient
	entered chan struct{}
}

func (b blockedCheckout) RepoAt(ctx context.Context, _ string) (app.RepoInfo, error) {
	close(b.entered)
	<-ctx.Done()
	return app.RepoInfo{}, ctx.Err()
}

func TestReservationDoesNotHoldWriterDuringCheckout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "state.db")
	slots := openSlots(t, path)
	other := openSlots(t, path)
	checkout := blockedCheckout{entered: make(chan struct{})}
	a := app.App{Slots: slots, GitHub: checkout}
	done := make(chan error, 1)
	go func() {
		_, err := a.Start(ctx, app.StartRequest{Dir: "/checkout", Issue: 1})
		done <- err
	}()
	select {
	case <-checkout.entered:
	case err := <-done:
		t.Fatalf("start exited before checkout: %v", err)
	case <-ctx.Done():
		t.Fatal("start never reached checkout")
	}
	if _, err := other.DB.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES ('test-write','committed')"); err != nil {
		t.Fatalf("writer could not commit while checkout was blocked: %v", err)
	}
	requireFull(t, other, 1)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("start: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("start never returned after checkout cancellation")
	}
	waitForUnlocked(t, slots, "start-reservation:1")
	reserve(t, other, testKey(2), 1)
}

func TestReservationRekeyPersistsResolvedCheckout(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	slots := openSlots(t, path)
	observer := openSlots(t, path)
	key := testKey(1)
	slot, err := slots.Acquire(ctx, task.Key{Number: key.Number}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Release()
	if err := slot.Rekey(ctx, key); err != nil {
		t.Fatal(err)
	}
	var repo task.Repo
	if err := observer.DB.QueryRow("SELECT repo FROM start_reservations WHERE number=1").Scan(&repo); err != nil || repo != key.Repo {
		t.Fatalf("reserved repository=%q err=%v, want %q", repo, err, key.Repo)
	}
	saveSlotTask(t, slots.DB, key, task.Planning, nil)
	reserve(t, observer, testKey(2), 2)
	requireFull(t, observer, 2)
}
