package wa

import (
	"context"
	"database/sql"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"path/filepath"
	"testing"
	"time"
)

func TestSessionSurvivesBriefWriteLock(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c, err := New(ctx, Options{DataDir: dir, Store: testClient(t).st})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()
	ctr := c.wm.Store.Container.(*sqlstore.Container)
	db, err := sql.Open("sqlite", filepath.Join(dir, "session.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	time.AfterFunc(150*time.Millisecond, func() {
		_, e := conn.ExecContext(ctx, "ROLLBACK")
		done <- e
	})
	err = ctr.LIDMap.PutLIDMapping(ctx, types.NewJID("123", types.HiddenUserServer), types.NewJID("456", types.DefaultUserServer))
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if err != nil {
		t.Fatal(err)
	}
}
