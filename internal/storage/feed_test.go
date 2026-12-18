// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"sort"
	"testing"

	"miniflux.app/v2/internal/model"
)

func feedIDs(feeds model.Feeds) []int64 {
	ids := make([]int64, len(feeds))
	for i, feed := range feeds {
		ids[i] = feed.ID
	}
	return ids
}

// TestByStateAndNameOrdering checks the full feed list ordering of the local
// fork: enabled feeds first, then feeds with unread entries, then feeds
// without parsing errors, then title (case-insensitive).
func TestByStateAndNameOrdering(t *testing.T) {
	feeds := model.Feeds{
		{ID: 5, Title: "Delta", ParsingErrorCount: 1},                 // enabled, fully read, error
		{ID: 1, Title: "Zulu", UnreadCount: 3},                        // enabled, unread, no error
		{ID: 8, Title: "Golf", Disabled: true, ParsingErrorCount: 3},  // disabled, fully read, error
		{ID: 3, Title: "Bravo", UnreadCount: 5, ParsingErrorCount: 2}, // enabled, unread, error
		{ID: 7, Title: "Foxtrot", Disabled: true},                     // disabled, fully read, no error
		{ID: 2, Title: "alpha", UnreadCount: 1},                       // enabled, unread, no error
		{ID: 6, Title: "Echo", UnreadCount: 7, Disabled: true},        // disabled, unread, no error
		{ID: 4, Title: "Charlie"},                                     // enabled, fully read, no error
	}

	sort.Sort(byStateAndName{feeds})

	// Enabled group: unread feeds first (no-error ones by title, then the
	// error feed), then fully read feeds (no-error, then error). Disabled
	// group follows the same inner ordering.
	expected := []int64{2, 1, 3, 4, 5, 6, 7, 8}
	for idx, feed := range feeds {
		if feed.ID != expected[idx] {
			t.Fatalf("position %d: expected feed ID %d, got %d (full order: %v)", idx, expected[idx], feed.ID, feedIDs(feeds))
		}
	}
}

// TestByStateAndNameUnreadIsBoolean ensures the unread key is a boolean
// has-unread test, not an unread-count comparison: within the has-unread
// group, title decides regardless of how large the unread counts are.
func TestByStateAndNameUnreadIsBoolean(t *testing.T) {
	feeds := model.Feeds{
		{ID: 1, Title: "Beta", UnreadCount: 100},
		{ID: 2, Title: "Alpha", UnreadCount: 1},
	}

	sort.Sort(byStateAndName{feeds})

	if feeds[0].ID != 2 || feeds[1].ID != 1 {
		t.Fatalf("expected title order [2 1] within the has-unread group, got %v", feedIDs(feeds))
	}
}
