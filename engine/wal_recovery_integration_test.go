package engine_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"simple-rdbms/engine"
	"simple-rdbms/value"
)

const walRecoveryDBEnv = "SIMPLE_RDBMS_WAL_RECOVERY_TEST_DB"

func TestWALRecovery(t *testing.T) {
	t.Run("SQL成功後に強制終了する", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "db")
		db, closeDB := openPersistentDatabase(t, path)
		executeSQL(t, db, "CREATE TABLE notes (id INT, body TEXT);")
		executeSQL(t, db, "INSERT INTO notes VALUES (1, 'before');")
		if err := closeDB(); err != nil {
			t.Fatal(err)
		}

		killWALWriterAfterInsert(t, path)

		want := []value.Value{{Type: value.TypeInt, Int: 42}, {Type: value.TypeText, Text: "committed"}}
		for i := 0; i < 2; i++ {
			reopened, closeReopened := openPersistentDatabase(t, path)
			assertQueryResult(t, reopened, "SELECT * FROM notes;", resultWithNotes(
				[]value.Value{{Type: value.TypeInt, Int: 1}, {Type: value.TypeText, Text: "before"}},
				want,
			))
			// 2回目の等価検索は構築済みの索引を使う。
			for j := 0; j < 2; j++ {
				assertQueryResult(t, reopened, "SELECT * FROM notes WHERE id = 42;", resultWithNotes(want))
			}
			if err := closeReopened(); err != nil {
				t.Fatal(err)
			}
		}
	})

	for _, scenario := range []struct{ name, want string }{
		{"WAL確定前のINSERT", "既存行のみ残る"},
		{"WAL確定後でページ更新前のINSERT", "追加行が1件だけ復元される"},
		{"複数ページの反映途中のDELETE", "削除の結果が全対象ページに反映される"},
		{"カタログへの反映途中のCREATE", "テーブルと列定義がそろって復元される"},
		{"WALの再生途中で強制終了", "次の再オープンで復旧が完了し、行が重複しない"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Skipf("WALの停止位置を接続後に有効化する。期待結果は「%s」", scenario.want)
		})
	}
}

func resultWithNotes(rows ...[]value.Value) *engine.Result {
	return &engine.Result{Columns: []string{"id", "body"}, Rows: rows}
}

func killWALWriterAfterInsert(t *testing.T, path string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWALRecoveryWriterProcess$")
	cmd.Env = append(os.Environ(), walRecoveryDBEnv+"="+path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// INSERTの成功通知を待つ。子のDBをCloseする前にプロセスを強制終了する。
	scanner := bufio.NewScanner(stdout)
	ready := scanner.Scan() && scanner.Text() == "insert-complete"
	scanErr := scanner.Err()
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	if !ready || scanErr != nil || killErr != nil || waitErr == nil || ctx.Err() != nil {
		t.Fatalf("子をINSERTの成功直後に終了できない。通知=%q 読み取り=%v 終了要求=%v 終了結果=%v タイムアウト=%v stderr=%s",
			scanner.Text(), scanErr, killErr, waitErr, ctx.Err(), stderr.String())
	}
}

func TestWALRecoveryWriterProcess(t *testing.T) {
	path := os.Getenv(walRecoveryDBEnv)
	if path == "" {
		return
	}
	db, _ := openPersistentDatabase(t, path)
	executeSQL(t, db, "INSERT INTO notes VALUES (42, 'committed');")
	if _, err := fmt.Fprintln(os.Stdout, "insert-complete"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
	t.Fatal("親プロセスによる強制終了を待たずに入力が閉じた")
}
