package store

import (
	"context"
	"testing"
	"time"
)

func TestSessionArtifactsUpsertRotationAndBlobGC(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sess, err := st.CreateSession(ctx, Session{
		Title:        "Artifacts test",
		ApprovalMode: "ask",
	})
	if err != nil {
		t.Fatal(err)
	}

	b1, err := st.PutBlob(ctx, BlobPurposeEditAfter, "text/plain; charset=utf-8", "plan.md", []byte("# v1"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := st.PutBlob(ctx, BlobPurposeEditAfter, "text/plain; charset=utf-8", "plan.md", []byte("# v2"))
	if err != nil {
		t.Fatal(err)
	}

	v1, err := st.UpsertSessionArtifact(ctx, SessionArtifact{
		SessionID: sess.ID,
		RelPath:   "plan.md",
		Title:     "v1",
		Kind:      ArtifactKindMarkdown,
		MIME:      "text/markdown; charset=utf-8",
		SizeBytes: 4,
		MTimeMS:   100,
		SHA256:    b1.SHA256,
		BlobID:    &b1.SHA256,
	})
	if err != nil || v1.Version != 1 || v1.PrevBlobID != nil {
		t.Fatalf("v1 upsert = (%+v, %v)", v1, err)
	}

	v2, err := st.UpsertSessionArtifact(ctx, SessionArtifact{
		SessionID: sess.ID,
		RelPath:   "plan.md",
		Title:     "v2",
		Kind:      ArtifactKindMarkdown,
		MIME:      "text/markdown; charset=utf-8",
		SizeBytes: 4,
		MTimeMS:   200,
		SHA256:    b2.SHA256,
		BlobID:    &b2.SHA256,
	})
	if err != nil || v2.Version != 2 || v2.PrevBlobID == nil || *v2.PrevBlobID != b1.SHA256 {
		t.Fatalf("v2 upsert = (%+v, %v)", v2, err)
	}

	// Both current and previous blobs must be owned by session and protected from GC.
	for _, sha := range []string{b1.SHA256, b2.SHA256} {
		owned, oErr := st.BlobOwnedBySession(ctx, sess.ID, sha)
		if oErr != nil || !owned {
			t.Fatalf("expected blob %s owned by session, got (%v, %v)", sha, owned, oErr)
		}
	}
	removed, err := st.SweepUnreferencedBlobs(ctx, time.Now().UTC().Add(time.Hour))
	if err != nil || len(removed) != 0 {
		t.Fatalf("expected GC to keep referenced artifact blobs, removed=%v err=%v", removed, err)
	}

	if err := st.DeleteSessionArtifact(ctx, sess.ID, v2.ID); err != nil {
		t.Fatal(err)
	}
	removed, err = st.SweepUnreferencedBlobs(ctx, time.Now().UTC().Add(time.Hour))
	if err != nil || len(removed) != 2 {
		t.Fatalf("expected GC to sweep both unreferenced blobs, removed=%v err=%v", removed, err)
	}
}
