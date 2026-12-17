package cards

import (
	"strings"
	"testing"
)

func TestDeckScope(t *testing.T) {
	div := int64(5)
	cases := []struct {
		actor                    Actor
		allowed, private, scoped bool
	}{
		{Actor{Role: "student", DivisionID: &div, AccountID: 7}, true, true, true},
		{Actor{Role: "student"}, false, false, false},
		{Actor{Role: "admin", OrganizationAdmin: true}, true, false, false},
		{Actor{Role: "staff_admin", DivisionID: &div}, false, false, false},
		{Actor{Role: "staff_admin", DivisionID: &div, Permissions: map[string]Permission{"train": {View: true}}}, true, false, true},
	}
	for _, c := range cases {
		clause, _, err := deckAccess(c.actor)
		if (err == nil) != c.allowed || strings.Contains(clause, "private") != c.private || strings.Contains(clause, "division_id") != c.scoped {
			t.Fatalf("scope for %s: %s %v", c.actor.Role, clause, err)
		}
	}
}
func TestDeckProgressIdentity(t *testing.T) {
	data := DeckInput{Name: " A ", Wall: "w1-23-15", Cards: []DeckItem{{Question: " Q ", Answer: "A"}, {Question: "B", Answer: "C"}}}
	old, _, seq, e := encodeItems(data, nil, 0)
	if e != nil || seq != 2 {
		t.Fatal(e, seq)
	}
	data.Cards = []DeckItem{data.Cards[1], {Question: "D", Answer: "E"}}
	raw, _, seq, e := encodeItems(data, old, seq)
	if e != nil || seq != 3 {
		t.Fatal(e, seq)
	}
	cards, e := deckCards(15, raw)
	if e != nil || cards[0].Ref != "deck:15:2" || cards[1].Ref != "deck:15:3" {
		t.Fatal(cards, e)
	}
	data.Cards[1] = data.Cards[0]
	if _, _, _, e = encodeItems(data, old, seq); e == nil {
		t.Fatal("duplicate accepted")
	}
	data.Cards = data.Cards[:1]
	data.Wall = "w1-24-0"
	if _, _, _, e = encodeItems(data, old, seq); e == nil {
		t.Fatal("invalid artwork accepted")
	}
}
