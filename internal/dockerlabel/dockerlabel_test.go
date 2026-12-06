package dockerlabel

import (
	"reflect"
	"testing"
)

func TestParseKeepsWellFormedPairsOnly(t *testing.T) {
	got := parse(" factory.out=ab12 , factory.pid=4242,BAD=x,x=--rm y,=v,ticket=beads:agencia-ia-x8m.4.1")
	want := []string{"--label", "factory.out=ab12", "--label", "factory.pid=4242", "--label", "ticket=beads:agencia-ia-x8m.4.1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q", got)
	}
	if parse("") != nil {
		t.Fatal("no variable, no labels")
	}
}
