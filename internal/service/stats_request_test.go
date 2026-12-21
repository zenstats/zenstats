package service

import (
	"errors"
	"testing"

	"github.com/zenstats/zenstats/internal/service/stats"
)

func TestStatsSortAndFilterParameters(t *testing.T) {
	order, err := parseOrderBy([][]string{{"visit:country", "ASC"}, {"visitors"}}, nil)
	if err != nil || len(order) != 2 || order[0].Dimension != "visit:country" || order[0].Direction != "asc" || order[1].Direction != "desc" {
		t.Fatalf("unexpected order: %v, %v", order, err)
	}
	if filters, err := parseRequestFilters("[]"); err != nil || len(filters) != 0 {
		t.Fatalf("unexpected empty filters: %v, %v", filters, err)
	}
	_, err = parseRequestFilters("{}")
	var ve *stats.ValidationError
	if !errors.As(err, &ve) || ve.StatusCode != 400 {
		t.Fatalf("expected filter validation error, got %v", err)
	}
}
