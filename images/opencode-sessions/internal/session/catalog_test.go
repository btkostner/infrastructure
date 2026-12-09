package session

import (
	"sync"
	"strings"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/btkostner/infrastructure/images/opencode-sessions/migrations"
)

func TestCatalogMigrationBackfillsStoredProjection(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "source", "catalog-backfill")
	if err != nil { t.Fatal(err) }
	if _, err = s.db.Exec(ctx, `DROP TRIGGER stage_session_catalog ON sessions; DROP FUNCTION stage_session_catalog();
		ALTER TABLE sessions DROP COLUMN catalog_recheck,DROP COLUMN catalog_published,DROP COLUMN catalog_failures,DROP COLUMN catalog_due,DROP COLUMN catalog_token`); err != nil { t.Fatal(err) }
	if _, err = s.db.Exec(ctx, `INSERT INTO sessions(id,root_id,state,projection) VALUES('catalog-backfill-session',$1,'ready','{"data":{"id":"catalog-backfill-session"}}')`,root.ID); err != nil { t.Fatal(err) }
	if err = s.Migrate(ctx,migrations.PrimaryCatalog); err != nil { t.Fatal(err) }
	var token string
	var due *time.Time
	var published bool
	if err=s.db.QueryRow(ctx,`SELECT catalog_token::text,catalog_due,catalog_published FROM sessions WHERE id='catalog-backfill-session'`).Scan(&token,&due,&published);err!=nil {t.Fatal(err)}
	if token==""||due==nil||published {t.Fatalf("backfilled publication token=%q due=%v published=%v",token,due,published)}
}

func TestCatalogPublicationSerializesConcurrentCallbacks(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "source", "catalog-lock")
	if err != nil { t.Fatal(err) }
	projection := []byte(`{"data":{"id":"catalog-lock-session"}}`)
	if _, err = s.db.Exec(ctx, `INSERT INTO sessions(id,root_id,state,projection) VALUES('catalog-lock-session',$1,'ready',$2)`,root.ID,projection); err != nil { t.Fatal(err) }
	entered, release, secondStarted := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func(){close(release)})
	var active, maximum atomic.Int32
	callback := func(block bool) func(context.Context,CatalogPublication) error {
		return func(context.Context,CatalogPublication) error {
			if n:=active.Add(1); n>maximum.Load() { maximum.Store(n) }
			defer active.Add(-1)
			if block { close(entered); <-release }
			return nil
		}
	}
	firstDone := make(chan error,1)
	go func(){ _,e:=s.PublishCatalog(ctx,"catalog-lock-session",callback(true)); firstDone<-e }()
	select {
	case <-entered:
	case err := <-firstDone:
		t.Fatalf("publication exited before callback: %v",err)
	case <-time.After(time.Second):
		t.Fatal("publication callback was not entered")
	}
	secondDone := make(chan error,1)
	go func(){ close(secondStarted); _,e:=s.PublishCatalog(ctx,"catalog-lock-session",callback(false)); secondDone<-e }()
	<-secondStarted
	select { case <-secondDone: t.Fatal("second publication bypassed the session row lock"); case <-time.After(50*time.Millisecond): }
	releaseOnce.Do(func(){close(release)})
	if err=<-firstDone; err!=nil { t.Fatal(err) }
	if err=<-secondDone; err!=nil { t.Fatal(err) }
	if maximum.Load()!=1 { t.Fatalf("overlapping publication callbacks: max=%d",maximum.Load()) }
}


func TestCatalogRepublishesUpdatedProjectionOnce(t *testing.T) {
	s:=testStore(t)
	ctx:=context.Background()
	root,err:=s.Admit(ctx,"source","catalog-refresh")
	if err!=nil {t.Fatal(err)}
	const id="catalog-refresh-session"
	initial:=[]byte(`{"data":{"id":"catalog-refresh-session","title":"before"}}`)
	if _,err=s.db.Exec(ctx,`INSERT INTO sessions(id,root_id,state,projection) VALUES($1,$2,'ready',$3)`,id,root.ID,initial);err!=nil {t.Fatal(err)}
	var seen []string
	callback:=func(_ context.Context,p CatalogPublication)error{seen=append(seen,string(p.Projection));return nil}
	if err=s.PublishPendingCatalog(ctx,1,callback);err!=nil {t.Fatal(err)}
	if len(seen)!=1||!strings.Contains(seen[0],`"title": "before"`) {t.Fatalf("initial publication=%q",seen)}
	updated:=[]byte(`{"data":{"id":"catalog-refresh-session","title":"after"}}`)
	if err=s.RefreshSessionProjection(ctx,root.ID,id,updated);err!=nil {t.Fatal(err)}
	if err=s.PublishPendingCatalog(ctx,1,callback);err!=nil {t.Fatal(err)}
	if len(seen)!=2||!strings.Contains(seen[1],`"title": "after"`) {t.Fatalf("updated publication=%q",seen)}
	if err=s.PublishPendingCatalog(ctx,1,callback);err!=nil {t.Fatal(err)}
	if len(seen)!=2 {t.Fatalf("unchanged projection repeated publication: %q",seen)}
}
func TestCatalogPendingFailureRecoversAndUnknownIDsStayUnmapped(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx,"source","catalog-retry")
	if err!=nil { t.Fatal(err) }
	if _,err=s.db.Exec(ctx,`INSERT INTO sessions(id,root_id,state,projection) VALUES('catalog-retry-session',$1,'ready','{"data":{"id":"catalog-retry-session"}}')`,root.ID); err!=nil { t.Fatal(err) }
	boom:=errors.New("native unavailable")
	if err=s.PublishPendingCatalog(ctx,1,func(context.Context,CatalogPublication)error{return boom}); !errors.Is(err,boom) { t.Fatalf("failed publication error=%v",err) }
	var failures int
	var due time.Time
	if err=s.db.QueryRow(ctx,`SELECT catalog_failures,catalog_due FROM sessions WHERE id='catalog-retry-session'`).Scan(&failures,&due); err!=nil { t.Fatal(err) }
	if failures!=1 || !due.After(time.Now()) { t.Fatalf("failed publication retry state: failures=%d due=%s",failures,due) }
	if _,err=s.db.Exec(ctx,`UPDATE sessions SET catalog_due=clock_timestamp()-interval '1 second' WHERE id='catalog-retry-session'`); err!=nil { t.Fatal(err) }
	called:=false
	if err=s.PublishPendingCatalog(ctx,1,func(_ context.Context,p CatalogPublication)error{called=true;if p.Token==""||p.Deleted { t.Errorf("unexpected publication: %+v",p) };return nil });err!=nil { t.Fatal(err) }
	if !called { t.Fatal("due publication was not retried") }
	var published bool
	if err=s.db.QueryRow(ctx,`SELECT catalog_published FROM sessions WHERE id='catalog-retry-session'`).Scan(&published);err!=nil||!published { t.Fatalf("publication ack=%v err=%v",published,err) }
	called=false
	if ok,e:=s.PublishCatalog(ctx,"primary-legacy-id",func(context.Context,CatalogPublication)error{called=true;return nil});e!=nil||ok||called { t.Fatalf("unmapped primary ID publication: ok=%v called=%v err=%v",ok,called,e) }
	if err=s.PublishSessionTombstone(ctx,"primary-legacy-id",func(context.Context,CatalogPublication)error{called=true;return nil});!errors.Is(err,pgx.ErrNoRows) { t.Fatalf("unmapped tombstone error=%v",err) }
}


func TestCatalogDeleteFailureDoesNotTombstone(t *testing.T) {
	s:=testStore(t)
	ctx:=context.Background()
	root,err:=s.Admit(ctx,"source","catalog-delete-failure")
	if err!=nil {t.Fatal(err)}
	if _,err=s.db.Exec(ctx,`INSERT INTO sessions(id,root_id,state,projection) VALUES('catalog-delete-failure-session',$1,'ready','{"data":{"id":"catalog-delete-failure-session"}}')`,root.ID);err!=nil {t.Fatal(err)}
	op,err:=s.RequestSessionDelete(ctx,root.ID,"catalog-delete-failure-session","/api/session/catalog-delete-failure-session")
	if err!=nil {t.Fatal(err)}
	claimed,err:=s.ClaimOperation(ctx,op.ID,"")
	if err!=nil {t.Fatal(err)}
	if err=s.ObserveOperation(ctx,claimed,400,[]byte(`{"error":"bad request"}`),"application/json");err!=nil {t.Fatal(err)}
	_,state,deletePending,err:=s.SessionRoute(ctx,"catalog-delete-failure-session")
	if err!=nil {t.Fatal(err)}
	var recheck bool
	if err=s.db.QueryRow(ctx,`SELECT catalog_recheck FROM sessions WHERE id='catalog-delete-failure-session'`).Scan(&recheck);err!=nil {t.Fatal(err)}
	if state!="ready"||!deletePending||recheck {t.Fatalf("failed delete altered worker catalog: state=%q deletePending=%v recheck=%v",state,deletePending,recheck)}
}
func TestCatalogDeleteRetiresWorkerDescendantsAndKeepsTombstones(t *testing.T) {
	s:=testStore(t)
	ctx:=context.Background()
	root,err:=s.Admit(ctx,"source","catalog-tree")
	if err!=nil { t.Fatal(err) }
	for _,row:=range []struct{id,parent string}{{"catalog-parent",""},{"catalog-child","catalog-parent"}} {
		if _,err=s.db.Exec(ctx,`INSERT INTO sessions(id,root_id,parent_id,state,projection) VALUES($1,$2,NULLIF($3,''),'ready',jsonb_build_object('data',jsonb_build_object('id',$1::text)))`,row.id,root.ID,row.parent);err!=nil { t.Fatal(err) }
	}
	tx,err:=s.db.Begin(ctx);if err!=nil {t.Fatal(err)}
	if err=retireCatalogTree(ctx,tx,root.ID,"catalog-parent");err!=nil {t.Fatal(err)}
	if err=tx.Commit(ctx);err!=nil {t.Fatal(err)}
	var count int
	if err=s.db.QueryRow(ctx,`SELECT count(*) FROM sessions WHERE id IN ('catalog-parent','catalog-child') AND state='deleted' AND catalog_token IS NOT NULL AND catalog_recheck AND catalog_due IS NOT NULL`).Scan(&count);err!=nil {t.Fatal(err)}
	if count!=2 {t.Fatalf("worker tombstones staged=%d",count)}
	var order []string
	if err=s.PublishPendingCatalog(ctx,2,func(_ context.Context,p CatalogPublication)error{order=append(order,p.SessionID);if !p.Deleted||len(p.Projection)!=0 {t.Errorf("unexpected tombstone publication: %+v",p)};return nil});err!=nil {t.Fatal(err)}
	if len(order)!=2 {t.Fatalf("published tombstones=%v",order)}
	if order[0]!="catalog-child" {t.Fatalf("tombstones not child-first: %v",order)}
}

