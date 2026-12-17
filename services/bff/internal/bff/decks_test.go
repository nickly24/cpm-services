package bff

import (
	"net/url"
	"testing"
)

func TestDeckEndpoints(t *testing.T) {
	for _, p := range []string{"decks", "decks/1", "sections/deck/1"} {
		if cardsRoute("GET", p) == "" || cardsQuery("GET", p, url.Values{"account_id": {"5"}}) {
			t.Fatal(p)
		}
	}
	if cardsRoute("POST", "decks") == "" || cardsRoute("PUT", "sections/deck/1/settings") == "" || cardsRoute("DELETE", "decks/1") != "" || cardsRoute("GET", "decks/01") != "" {
		t.Fatal("invalid deck route policy")
	}
}
