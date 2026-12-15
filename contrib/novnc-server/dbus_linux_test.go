//go:build linux

package main

import "testing"

func TestDbusListNames(t *testing.T) {
	d, err := dbusConnect()
	if err != nil {
		t.Skip("no session bus:", err)
	}
	rep, err := d.call("org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "ListNames", "")
	if err != nil {
		t.Fatal(err)
	}
	names, _ := (&dbusReader{b: rep.body}).value("as").([]any)
	found := false
	for _, n := range names {
		if n == "org.freedesktop.DBus" {
			found = true
		}
	}
	if !found || d.unique == "" {
		t.Fatalf("names %v unique %q", names, d.unique)
	}
	// a{sv} round trip through the reader
	w := &dbusWriter{}
	if err := w.value("a{sv}", map[string]dbusVar{"a": {"u", uint32(7)}, "b": {"s", "x"}, "c": {"(ii)", nil}}); err == nil {
		t.Log("struct sending is not expected to work")
	}
	w = &dbusWriter{}
	w.value("a{sv}", map[string]dbusVar{"a": {"u", uint32(7)}, "b": {"s", "x"}, "d": {"d", 1.5}, "t": {"b", true}})
	m := (&dbusReader{b: w.b}).value("a{sv}").(map[string]any)
	if m["a"] != uint32(7) || m["b"] != "x" || m["d"] != 1.5 || m["t"] != true {
		t.Fatalf("round trip: %v", m)
	}
}
