package cloudstore

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// onEachStore runs test on an empty SQLite store and on an empty Firestore store, so that the two
// stay in step. The Firestore run needs an emulator: `mise run test:firestore` starts one.
func onEachStore(t *testing.T, test func(t *testing.T, st Store)) {
	t.Run("sqlite", func(t *testing.T) { test(t, openTestSQLite(t)) })
	t.Run("firestore", func(t *testing.T) { test(t, openTestFirestore(t)) })
}

var testProjects atomic.Int64

// openTestFirestore opens an empty Firestore database on the emulator.
func openTestFirestore(t *testing.T) *FirestoreStore {
	t.Helper()
	host := os.Getenv("FIRESTORE_EMULATOR_HOST")
	if host == "" {
		t.Skip("no Firestore emulator: run `mise run test:firestore`")
	}
	// Each project is a separate database, so a new name gives an empty one.
	project := fmt.Sprintf("test-%d-%d", time.Now().UnixNano(), testProjects.Add(1))
	conn, err := grpc.NewClient(host, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithStreamInterceptor(refuseIndexQueries(t)))
	if err != nil {
		t.Fatal(err)
	}
	client, err := firestore.NewClient(context.Background(), project, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	st := &FirestoreStore{client: client, box: testBox(t)}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// storeNow returns the current time in microseconds, because Firestore keeps no more than that. Linux
// clocks count nanoseconds, so a test that compares time.Now() with a stored time fails there, but not on macOS.
func storeNow() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

// rawUserTokens returns a user's tokens as the database holds them.
func rawUserTokens(t *testing.T, st Store, sub string) (refresh, access string) {
	t.Helper()
	ctx := context.Background()
	switch st := st.(type) {
	case *SQLiteStore:
		if err := st.db.QueryRowContext(ctx, `SELECT refresh_token_enc, access_token_enc FROM users WHERE google_sub = ?`, sub).Scan(&refresh, &access); err != nil {
			t.Fatal(err)
		}
	case *FirestoreStore:
		snap, err := st.client.Collection("users").Doc(sub).Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		refresh, _ = snap.Data()["refresh_token_enc"].(string)
		access, _ = snap.Data()["access_token_enc"].(string)
	}
	return refresh, access
}

// setClipUpdatedAt makes a clip look like it last changed at the given time.
func setClipUpdatedAt(t *testing.T, st Store, clipID string, at time.Time) {
	t.Helper()
	var err error
	switch st := st.(type) {
	case *SQLiteStore:
		_, err = st.db.ExecContext(context.Background(), `UPDATE clips SET updated_at = ? WHERE id = ?`, unixNanoOrZero(at), clipID)
	case *FirestoreStore:
		_, err = st.client.Collection("clips").Doc(clipID).Update(context.Background(), []firestore.Update{{Path: "updated_at", Value: at}})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// setLegacyAutoSave stores the auto-save choice the way old versions did.
func setLegacyAutoSave(t *testing.T, st Store, slug, sub string, at time.Time) {
	t.Helper()
	var err error
	switch st := st.(type) {
	case *SQLiteStore:
		_, err = st.db.ExecContext(context.Background(), `UPDATE arcade_profiles SET auto_save_sessions = 1, auto_save_enabled_at = ? WHERE arcade_slug = ? AND user_sub = ?`, unixNanoOrZero(at), slug, sub)
	case *FirestoreStore:
		_, err = st.client.Collection("arcades").Doc(slug).Collection("profiles").Doc(sub).Update(context.Background(), []firestore.Update{{Path: "auto_save_sessions", Value: true}, {Path: "auto_save_enabled_at", Value: at}})
	}
	if err != nil {
		t.Fatal(err)
	}
}
