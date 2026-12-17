package officerapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A cancelled entry and the override flag reach the site, and the site's two
// kinds of 409 come back apart: a priority conflict sets PriorityConflict,
// a same-item duplicate does not (both keep Duplicate for "Record anyway").
func TestSubmitBidsCheckedConflicts(t *testing.T) {
	var got map[string]any
	reply := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, reply)
	}))
	defer srv.Close()

	c := New("key")
	c.baseURL = srv.URL
	req := BidsRequest{
		ItemName: "Ornate Greatblade",
		Entries: []BidEntry{
			{CharacterName: "Hakammer", Tier: "Low Bid", OccurredAt: "2026-12-15T01:54:36Z", IsWinner: true},
			{CharacterName: "Takkisina", Tier: "Low Bid", OccurredAt: "2026-12-15T01:54:30Z", Cancelled: true},
		},
		ConfirmPriorityOverride: true,
	}

	reply = `{"error":"Check the winner","priorityConflicts":[{"winner":"Hakammer","loser":"Takkisina"}]}`
	out, err := c.SubmitBidsChecked(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Duplicate || !out.PriorityConflict || out.DuplicateMessage != "Check the winner" {
		t.Fatalf("priority 409: got %+v", out)
	}
	entries := got["entries"].([]any)
	if entries[0].(map[string]any)["cancelled"] != nil {
		t.Errorf("winner should omit cancelled, got %v", entries[0])
	}
	if entries[1].(map[string]any)["cancelled"] != true {
		t.Errorf("cancelled entry should send cancelled:true, got %v", entries[1])
	}
	if got["confirmPriorityOverride"] != true {
		t.Errorf("confirmPriorityOverride not sent: %v", got)
	}

	reply = `{"error":"already recorded","duplicate":{"lootEventId":1}}`
	out, err = c.SubmitBidsChecked(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Duplicate || out.PriorityConflict {
		t.Fatalf("duplicate 409: got %+v", out)
	}
}
