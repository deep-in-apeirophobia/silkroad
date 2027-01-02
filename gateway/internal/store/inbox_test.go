package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A database from before the inbox keeps its messages and links.
func TestInboxMigrationKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gw.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	before := 0
	for i, m := range migrations {
		if m == inboxSchema {
			before = i
		}
	}
	for _, q := range append(append([]string(nil), migrations[:before]...),
		`INSERT INTO messages (id,identity,channel,recipient,address,to_owner,subject,body,thread_url,status,next_attempt_at,created_at,updated_at)
		 VALUES ('msg_1','a','telegram','owner','1',1,'','hi','','queued',0,0,0)`,
		`INSERT INTO page_shares (id,page,generation) VALUES ('s1','site','g')`,
		"PRAGMA user_version = "+strconv.Itoa(before)) {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if m, err := s.ClaimDue(ctx, time.Now(), time.Now(), 5); err != nil || len(m) != 1 || m[0].Inbox != "" {
		t.Fatal(m, err)
	}
	if v, err := s.GetShare(ctx, "s1"); err != nil || v.ConversationID != "" {
		t.Fatal(v, err)
	}
}

func TestCleanLine(t *testing.T) {
	for in, want := range map[string]string{
		"  Sara \n Lee\t":         "Sara Lee",
		"a\x00b\x1b[31m":          "ab[31m",
		"‮evil​ name":             "evil name",
		"​ ​":                     "",
		strings.Repeat("é", 100):  strings.Repeat("é", 64),
		strings.Repeat("abc ", 9): strings.TrimSpace(strings.Repeat("abc ", 9)),
	} {
		if got := CleanLine(in, 64); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
