package models

import (
	"gorm.io/gorm"
	"reflect"
	"testing"
)

func TestSubscriptionNodeOrder(t *testing.T) {
	first := Node{ID: 1, Name: "Same"}
	second := Node{ID: 2, Name: "Same"}
	third := Node{ID: 3, Name: "Name, with comma"}
	sub := Subcription{Nodes: []Node{first, second, third}, NodeOrder: encodeNodeOrder([]Node{third, second, first})}
	second.Name = "Renamed"
	sub.Nodes[1] = second
	sub.OrderNodes()
	if want := []Node{third, second, first}; !reflect.DeepEqual(sub.Nodes, want) {
		t.Fatalf("ID order after rename: got %+v, want %+v", sub.Nodes, want)
	}

	sub.Nodes = []Node{first, second, third}
	sub.NodeOrder = "Renamed,Same"
	sub.OrderNodes()
	if want := []Node{second, first, third}; !reflect.DeepEqual(sub.Nodes, want) {
		t.Fatalf("legacy order: got %+v, want %+v", sub.Nodes, want)
	}
}
func TestSubscriptionRelayOrder(t *testing.T) {
	sub := Subcription{RelayOrder: "[3,1,3]", RelayRoutes: []RelayRoute{{Model: gorm.Model{ID: 1}}, {Model: gorm.Model{ID: 2}}, {Model: gorm.Model{ID: 3}}}}
	sub.OrderRelayRoutes()
	if got := encodeRelayOrder(sub.RelayRoutes); got != "[3,1,2]" {
		t.Fatalf("unexpected relay order: %s", got)
	}
	sub.RelayOrder = ""
	sub.OrderRelayRoutes()
	if got := encodeRelayOrder(sub.RelayRoutes); got != "[3,1,2]" {
		t.Fatalf("legacy relay order changed: %s", got)
	}
}
func TestLegacyCommaNodeNameOrder(t *testing.T) {
	sub := Subcription{NodeOrder: "Name, with comma,Same", Nodes: []Node{
		{ID: 1, Name: "Same"},
		{ID: 2, Name: "Name, with comma"},
	}}
	sub.OrderNodes()
	if sub.Nodes[0].ID != 2 || sub.Nodes[1].ID != 1 {
		t.Fatalf("unexpected legacy order: %+v", sub.Nodes)
	}
}
