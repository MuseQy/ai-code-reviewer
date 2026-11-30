package model

import "testing"

func TestTaskMessageValidation(t *testing.T) {
	for _, raw := range []string{`null`, `{`, `{"version":2,"task_id":"review-11111111111111111111111111111111"}`, `{"version":1,"task_id":"wrong"}`} {
		if _, err := ParseTaskMessage([]byte(raw)); err == nil {
			t.Fatalf("invalid message accepted: %s", raw)
		}
	}
	if _, err := ParseTaskMessage([]byte(`{"version":1,"task_id":"review-11111111111111111111111111111111"}`)); err != nil {
		t.Fatal(err)
	}
}
