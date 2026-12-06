package antigravity

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCost(t *testing.T) {
	// Flash: 1M in = $0.075, 1M out = $0.30, 1M cache = $0.01875
	cost, ok := Cost("gemini-3.8-flash", 1_000_000, 1_000_000, 1_000_000)
	if !ok {
		t.Fatal("expected ok")
	}
	expected := 0.075 + 0.30 + 0.01875
	if math.Abs(cost-expected) > 1e-6 {
		t.Fatalf("got cost %f, expected %f", cost, expected)
	}

	// Pro: 1M in = $1.25, 1M out = $5.00
	costPro, ok := Cost("gemini-3.8-pro", 1_000_000, 1_000_000, 0)
	if !ok {
		t.Fatal("expected ok")
	}
	expectedPro := 1.25 + 5.00
	if math.Abs(costPro-expectedPro) > 1e-6 {
		t.Fatalf("got cost %f, expected %f", costPro, expectedPro)
	}
}

func TestBucketUsedPercent(t *testing.T) {
	b := Bucket{RemainingFraction: 0.85}
	if math.Abs(b.UsedPercent()-15.0) > 1e-6 {
		t.Fatalf("expected 15%% used, got %f", b.UsedPercent())
	}
}

func TestParseTranscript(t *testing.T) {
	tmp := t.TempDir()
	p := filepath.Join(tmp, "transcript.jsonl")

	line1 := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-11-21T10:00:00Z","content":"hello"}` + "\n"
	line2 := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-21T10:00:05Z","model":"gemini-3.8-flash-high","input_tokens":6000,"cache_read_tokens":5000,"output_tokens":200}` + "\n"
	if err := os.WriteFile(p, []byte(line1+line2), 0o644); err != nil {
		t.Fatal(err)
	}

	since := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	rows := parseTranscript(p, "test-proj", since)
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	r := rows[0]
	if r.Model != "gemini-3.8-flash-high" || r.Project != "test-proj" || r.Input != 1000 || r.CacheRead != 5000 || r.Output != 200 {
		t.Fatalf("unexpected row: %+v", r)
	}
	if r.Cost <= 0 {
		t.Fatalf("expected positive cost, got %f", r.Cost)
	}
}

func TestQuotaParsing(t *testing.T) {
	sample := `{
		"response": {
			"groups": [
				{
					"displayName": "Gemini Models",
					"description": "Models within this group",
					"buckets": [
						{
							"bucketId": "gemini-weekly",
							"displayName": "Weekly Limit Remaining",
							"window": "weekly",
							"remainingFraction": 0.95,
							"resetTime": "2026-11-28T08:57:21Z"
						}
					]
				}
			],
			"description": "Pool description"
		}
	}`

	var raw struct {
		Response struct {
			Groups      []Group `json:"groups"`
			Description string  `json:"description"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(sample), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw.Response.Groups) != 1 || raw.Response.Groups[0].Name != "Gemini Models" {
		t.Fatalf("unexpected groups: %+v", raw.Response.Groups)
	}
	bucket := raw.Response.Groups[0].Buckets[0]
	if bucket.ID != "gemini-weekly" || math.Abs(bucket.UsedPercent()-5.0) > 1e-6 {
		t.Fatalf("unexpected bucket: %+v", bucket)
	}
}
