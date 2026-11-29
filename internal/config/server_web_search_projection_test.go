package config

import "testing"

// The projection must carry the flag: sender construction reads ModelEntry, so
// a flag that stops at Endpoint would never reach the wire.
func TestProjectToModelEntry_CarriesServerWebSearch(t *testing.T) {
	ep := Endpoint{
		ID: "ds", Provider: "deepseek", ServerWebSearch: true,
		Models: []EndpointModel{{Model: "deepseek-flash"}},
	}
	entry := projectToModelEntry(ep, ep.Models[0])
	if !entry.ServerWebSearch {
		t.Errorf("projected ServerWebSearch = false, want true")
	}

	off := ep
	off.ServerWebSearch = false
	if projectToModelEntry(off, off.Models[0]).ServerWebSearch {
		t.Errorf("projected ServerWebSearch = true when the endpoint flag is false")
	}
}
