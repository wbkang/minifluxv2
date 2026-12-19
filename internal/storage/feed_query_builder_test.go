// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"strings"
	"testing"

	"miniflux.app/v2/internal/model"
)

// TestFeedListSortingUsesLowerTitle asserts that the ORDER BY generated for
// the feed list queries sorts titles case-insensitively: the title term is
// lower(f.title), followed by the plain title only as a deterministic
// tiebreak for titles that differ solely by case. The database-collation
// term "title" must not appear before lower(f.title).
func TestFeedListSortingUsesLowerTitle(t *testing.T) {
	builder := (&Storage{}).NewFeedQueryBuilder(1).
		WithSorting("disabled", "asc").
		WithSortingExpression("(NOT EXISTS (SELECT 1 FROM entries e WHERE e.feed_id = f.id AND e.user_id = f.user_id AND e.status = 'unread'))", "asc").
		WithSortingExpression("(f.parsing_error_count > 0)", "asc").
		WithSortingExpression("lower(f.title)", model.DefaultFeedSortingDirection)

	expected := ` ORDER BY "disabled" ASC, (NOT EXISTS (SELECT 1 FROM entries e WHERE e.feed_id = f.id AND e.user_id = f.user_id AND e.status = 'unread')) ASC, (f.parsing_error_count > 0) ASC, lower(f.title) ASC, f.title ASC`
	if got := builder.buildSorting(); got != expected {
		t.Fatalf("Unexpected sorting clause:\n got: %s\nwant: %s", got, expected)
	}

	if strings.Contains(builder.buildSorting(), `"title" ASC`) {
		t.Fatal("Sorting clause must not contain the database-collation title term")
	}
}

// TestLatestEntryDatesQuery asserts that the query used for the per-feed
// newest entry publication date aggregates max(published_at) over the
// entries of the builder's user, and picks up the category filter with the
// next positional argument when one is set.
func TestLatestEntryDatesQuery(t *testing.T) {
	builder := (&Storage{}).NewFeedQueryBuilder(1).WithCounters()

	query := builder.buildLatestEntryDatesQuery()
	for _, fragment := range []string{"max(e.published_at)", "e.user_id = $1", "GROUP BY"} {
		if !strings.Contains(query, fragment) {
			t.Fatalf("Latest entry dates query is missing %q:\n%s", fragment, query)
		}
	}
	if strings.Contains(query, "category_id") {
		t.Fatalf("Latest entry dates query must not filter by category without WithCategoryID:\n%s", query)
	}

	builder.WithCategoryID(42)
	query = builder.buildLatestEntryDatesQuery()
	if !strings.Contains(query, "f.category_id = $2") {
		t.Fatalf("Latest entry dates query must filter by category as $2:\n%s", query)
	}
}
