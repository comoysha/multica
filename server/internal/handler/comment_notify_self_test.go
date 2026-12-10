package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestCreateComment_PropagatesNotifySelfInEventPayload(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	issueID := dbfx.Issue(t, "notify_self handler payload test")
	dbfx.Cleanup(t, `DELETE FROM comment WHERE issue_id = $1`, issueID)

	h := *testHandler
	h.Bus = events.New()

	var captured []bool
	h.Bus.Subscribe(protocol.EventCommentCreated, func(e events.Event) {
		payload, ok := e.Payload.(map[string]any)
		if !ok {
			t.Fatalf("unexpected payload type %T", e.Payload)
		}
		v, ok := payload["notify_self"].(bool)
		if !ok {
			t.Fatalf("expected bool notify_self in payload, got %T (%v)", payload["notify_self"], payload["notify_self"])
		}
		captured = append(captured, v)
	})

	cases := []struct {
		name string
		body map[string]any
		want bool
	}{
		{
			name: "omitted defaults to false",
			body: map[string]any{"content": "default comment"},
			want: false,
		},
		{
			name: "explicit false",
			body: map[string]any{"content": "explicit false comment", "notify_self": false},
			want: false,
		},
		{
			name: "explicit true",
			body: map[string]any{"content": "notify self comment", "notify_self": true},
			want: true,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out CommentResponse
			req := withURLParam(newRequest(http.MethodPost, "/api/issues/"+issueID+"/comments", tc.body), "id", issueID)
			testutil.Call(t, h.CreateComment, req).Want(http.StatusCreated).JSON(&out)
			if len(captured) != i+1 {
				t.Fatalf("published events = %d, want %d", len(captured), i+1)
			}
			if captured[i] != tc.want {
				t.Fatalf("payload[notify_self] = %v, want %v", captured[i], tc.want)
			}
		})
	}
}
