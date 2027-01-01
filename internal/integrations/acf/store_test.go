package acf

import (
	"context"
	"testing"
	"time"

	cf "github.com/w87x/acf"

	"atlas/internal/testutil"
)

func TestPostgresStoreCookies(t *testing.T) {
	d := testutil.DB(t)
	st := NewPostgresStore(d.Pool)
	ctx := context.Background()

	cks, err := st.Cookies(ctx, "example.com")
	if err != nil || len(cks) != 0 {
		t.Fatalf("fresh host: %d cookies, err %v", len(cks), err)
	}

	err = st.PutCookies(ctx, "Example.com", []*cf.Cookie{
		{Name: "cf_clearance", Value: "abc", Path: "/", Domain: "example.com"},
		{Name: "sess", Value: "xyz", Path: "/"}, // no domain: the store binds it to the host
		{Name: "dead", Value: "old", Path: "/", Expires: time.Now().Add(-time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	cks, err = st.Cookies(ctx, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(cks) != 2 {
		t.Fatalf("an expired cookie must not come back, got %d", len(cks))
	}
	byName := map[string]*cf.Cookie{}
	for _, c := range cks {
		byName[c.Name] = c
	}
	if byName["cf_clearance"].Value != "abc" || byName["sess"].Domain != "example.com" || byName["sess"].Value != "xyz" {
		t.Fatalf("cookie round trip wrong: %+v", byName)
	}

	// the same (host,name,path) is replaced, not duplicated
	if err := st.PutCookies(ctx, "example.com", []*cf.Cookie{{Name: "cf_clearance", Value: "def", Path: "/", Domain: "example.com"}}); err != nil {
		t.Fatal(err)
	}
	cks, _ = st.Cookies(ctx, "example.com")
	if len(cks) != 2 {
		t.Fatalf("upsert must not duplicate, got %d", len(cks))
	}
	for _, c := range cks {
		if c.Name == "cf_clearance" && c.Value != "def" {
			t.Fatalf("upsert must replace the value, got %q", c.Value)
		}
	}
}

func TestPostgresStoreClearance(t *testing.T) {
	d := testutil.DB(t)
	st := NewPostgresStore(d.Pool)
	ctx := context.Background()

	cl, err := st.Clearance(ctx, "example.com")
	if err != nil || cl != nil {
		t.Fatalf("fresh host: %+v, err %v", cl, err)
	}

	now := time.Now()
	exp := now.Add(time.Hour)
	if err := st.PutClearance(ctx, "example.com", "tok", "UA/1", now, exp); err != nil {
		t.Fatal(err)
	}
	cl, err = st.Clearance(ctx, "example.com")
	if err != nil || cl == nil || cl.Value != "tok" || cl.UserAgent != "UA/1" || cl.Hits != 1 {
		t.Fatalf("clearance round trip wrong: %+v, err %v", cl, err)
	}
	if cl.Expired(now) {
		t.Fatal("a clearance due in an hour must not be expired")
	}
	if !cl.Expired(now.Add(2 * time.Hour)) {
		t.Fatal("a clearance due in an hour must be expired two hours later")
	}
	if err := st.BumpClearance(ctx, "example.com"); err != nil {
		t.Fatal(err)
	}
	cl, _ = st.Clearance(ctx, "example.com")
	if cl.Hits != 2 {
		t.Fatalf("bump must count hits, got %d", cl.Hits)
	}
	if err := st.InvalidateClearance(ctx, "example.com"); err != nil {
		t.Fatal(err)
	}
	cl, err = st.Clearance(ctx, "example.com")
	if err != nil || cl != nil {
		t.Fatalf("invalidate must drop the row, got %+v err %v", cl, err)
	}
}

func TestPostgresStoreSitesAndClearSite(t *testing.T) {
	d := testutil.DB(t)
	st := NewPostgresStore(d.Pool)
	ctx := context.Background()

	if err := st.PutCookies(ctx, "example.com", []*cf.Cookie{
		{Name: "a", Value: "1", Path: "/"},
		{Name: "b", Value: "2", Path: "/", Expires: time.Now().Add(-time.Hour)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutClearance(ctx, "example.com", "tok", "UA/1", time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	sites, err := st.Sites(ctx)
	if err != nil || len(sites) != 1 {
		t.Fatalf("sites: %d, err %v", len(sites), err)
	}
	if sites[0].Host != "example.com" || sites[0].Cookies != 1 || sites[0].Hits != 1 {
		t.Fatalf("site summary wrong: %+v", sites[0])
	}
	if err := st.ClearSite(ctx, "example.com"); err != nil {
		t.Fatal(err)
	}
	sites, _ = st.Sites(ctx)
	if len(sites) != 0 {
		t.Fatalf("clear site must drop the host, got %+v", sites)
	}
	if cks, _ := st.Cookies(ctx, "example.com"); len(cks) != 0 {
		t.Fatalf("clear site must drop the cookies, got %d", len(cks))
	}
}

func TestPostgresStoreKV(t *testing.T) {
	d := testutil.DB(t)
	st := NewPostgresStore(d.Pool)
	ctx := context.Background()

	v, err := st.KVGet(ctx, "k")
	if err != nil || v != "" {
		t.Fatalf("missing key: %q, err %v", v, err)
	}
	if err := st.KVPut(ctx, "k", "v1"); err != nil {
		t.Fatal(err)
	}
	if err := st.KVPut(ctx, "k", "v2"); err != nil {
		t.Fatal(err)
	}
	if v, _ := st.KVGet(ctx, "k"); v != "v2" {
		t.Fatalf("kv round trip: %q", v)
	}
}

func TestPostgresStoreAttempts(t *testing.T) {
	d := testutil.DB(t)
	st := NewPostgresStore(d.Pool)
	ctx := context.Background()

	// the store keeps unix seconds, so the times come back second-truncated
	base := time.Now().Truncate(time.Second)
	for i, note := range []string{"first", "second", "third"} {
		if err := st.LogAttempt(ctx, cf.Attempt{Host: "example.com", URL: "https://example.com", At: base.Add(time.Duration(i) * time.Second), Engine: "goja", Status: "ok", MS: int64(i), Note: note}); err != nil {
			t.Fatal(err)
		}
	}
	att, err := st.Attempts(ctx, "example.com", 2)
	if err != nil || len(att) != 2 {
		t.Fatalf("attempts: %d, err %v", len(att), err)
	}
	if att[0].Note != "third" || att[1].Note != "second" {
		t.Fatalf("attempts must come back newest first: %+v", att)
	}
	if att[0].MS != 2 || !att[0].At.Equal(base.Add(2*time.Second)) {
		t.Fatalf("attempt fields wrong: %+v", att[0])
	}
	if att, err = st.Attempts(ctx, "example.com", 0); err != nil || len(att) != 3 {
		t.Fatalf("default limit: %d, err %v", len(att), err)
	}
	if att, _ = st.Attempts(ctx, "other.com", 10); len(att) != 0 {
		t.Fatalf("other host leaked: %d", len(att))
	}
}
