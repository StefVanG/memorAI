// Package usage counts the agent clients' calls of memorAI's MCP
// tools, per client, repo, tool and UTC day (agent adoption, task
// 3). The counts are an observation count, not memory: counts only —
// never arguments, results or text — they never enter recall, brief
// or rules, and rows older than retentionDays are pruned by the next
// record (db.WriteToolCall).
package usage

import (
	"context"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/sightings"
)

// dayFormat is the stored UTC day: fixed-width text, comparable.
const dayFormat = "2006-01-02"

// retentionDays is how long the counts are kept: a record drops
// every row whose day is strictly before the day minus retentionDays.
const retentionDays = 90

// Record stores one tool call of client on repo made at now,
// incrementing the row for the call's UTC day and pruning the rows
// beyond the retention. A client that fails sightings.Valid, or a
// tool name without the memorai_ prefix, is not stored and Record
// returns nil: a count must never fail the call that triggered it.
// The error it returns is db.WriteToolCall's; the caller drops it.
func Record(d *db.DB, client, repo, tool string, now time.Time) error {
	if !sightings.Valid(client) || !strings.HasPrefix(tool, "memorai_") {
		return nil
	}
	now = now.UTC()
	day := now.Format(dayFormat)
	pruneBefore := now.AddDate(0, 0, -retentionDays).Format(dayFormat)
	return d.WriteToolCall(context.Background(), client, repo, tool, day, pruneBefore)
}

// Counts returns, per tool name, the sum of the stored counts over
// clients, all repos, for the days from today − (days−1) through
// today (UTC). A client that never called contributes nothing.
func Counts(d *db.DB, clients []string, now time.Time, days int) (map[string]int, error) {
	out := make(map[string]int)
	if len(clients) == 0 {
		return out, nil
	}
	since := now.UTC().AddDate(0, 0, -(days - 1)).Format(dayFormat)
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(clients)), ",")
	args := make([]any, 0, len(clients)+1)
	for _, c := range clients {
		args = append(args, c)
	}
	args = append(args, since)
	rows, err := d.SQL().Query(
		`SELECT tool, SUM(n) FROM tool_calls WHERE client IN (`+placeholders+`) AND day >= ? GROUP BY tool`,
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tool string
		var n int
		if err := rows.Scan(&tool, &n); err != nil {
			return nil, err
		}
		out[tool] = n
	}
	return out, rows.Err()
}
