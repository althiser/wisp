package tunnel

import (
	"context"
	"testing"
)

func TestForeignTunnelRepointAndRestore(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	const other = "0b5e7c1a-9d3f-4e2a-8b6c-1f2e3d4c5b6a.cfargotunnel.com"
	w.sites.set("shop", "shop.example.com", "plain.example.com", "two.example.com", "shop.other.net")

	// Not connected: nothing is reported.
	w.cf.addRecord(zoneID, "CNAME", "shop.example.com", other)
	if _, ok, err := w.m.ForeignTunnelRecord(ctx, "shop.example.com"); ok || err != nil {
		t.Fatalf("before connecting: %v %v", ok, err)
	}
	w.connectToken()
	ours := w.m.Status().TunnelID + ".cfargotunnel.com"

	target, ok, err := w.m.ForeignTunnelRecord(ctx, "Shop.Example.com")
	if err != nil || !ok || target != other {
		t.Fatalf("foreign record: %q %v %v", target, ok, err)
	}
	// Not another tunnel, more than one record, outside the zones.
	w.cf.addRecord(zoneID, "A", "plain.example.com", "203.0.113.9")
	w.cf.addRecord(zoneID, "CNAME", "two.example.com", other)
	w.cf.addRecord(zoneID, "AAAA", "two.example.com", "2001:db8::1")
	for _, h := range []string{"plain.example.com", "two.example.com", "shop.other.net", "none.example.com"} {
		if _, ok, err := w.m.ForeignTunnelRecord(ctx, h); ok || err != nil {
			t.Fatalf("%s: %v %v", h, ok, err)
		}
	}
	// A changed target is refused.
	if err := w.m.RepointForeign(ctx, "shop", "shop.example.com", "elsewhere.cfargotunnel.com"); err == nil {
		t.Fatal("repointed a record that changed")
	}

	// Repoint: NextServer's own record replaces it and is remembered.
	if err := w.m.RepointForeign(ctx, "shop", "shop.example.com", other); err != nil {
		t.Fatal(err)
	}
	recs := w.cf.recordsNamed("shop.example.com")
	if len(recs) != 1 || recs[0].content != ours {
		t.Fatalf("after repoint %+v", recs)
	}
	if _, own := findRecord(w.m.config(), "shop.example.com"); !own {
		t.Fatal("the new record is not NextServer's")
	}
	if _, ok, _ := w.m.ForeignTunnelRecord(ctx, "shop.example.com"); ok {
		t.Fatal("NextServer's own record counted as another tunnel")
	}
	if err := w.m.RepointForeign(ctx, "shop", "shop.example.com", other); err != nil {
		t.Fatalf("repoint again: %v", err)
	}

	// Restore: NextServer's record goes, the old target comes back; again
	// is a no-op.
	if err := w.m.RestoreForeign(ctx, "shop", "shop.example.com", other); err != nil {
		t.Fatal(err)
	}
	recs = w.cf.recordsNamed("shop.example.com")
	if len(recs) != 1 || recs[0].typ != "CNAME" || recs[0].content != other || !recs[0].proxied {
		t.Fatalf("after restore %+v", recs)
	}
	if _, own := findRecord(w.m.config(), "shop.example.com"); own {
		t.Fatal("NextServer still claims the record")
	}
	if err := w.m.RestoreForeign(ctx, "shop", "shop.example.com", other); err != nil {
		t.Fatalf("restore again: %v", err)
	}
	if len(w.cf.recordsNamed("shop.example.com")) != 1 {
		t.Fatal("restore again added a record")
	}
	// Something else took the name meanwhile: not overwritten.
	if err := w.m.RestoreForeign(ctx, "shop", "plain.example.com", other); err == nil {
		t.Fatal("restored over another record")
	}
}

func TestWildcardOnlyRouteAndUnroute(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "dev.example.com", "own.example.com", "shop.other.net")
	w.cf.addRecord(zoneID, "CNAME", "*.example.com", aroTarget)
	if w.m.Connected("dev.example.com") {
		t.Fatal("connected before connecting")
	}
	if _, _, ok, err := w.m.WildcardOnly(ctx, "dev.example.com"); ok || err != nil {
		t.Fatalf("before connecting: %v %v", ok, err)
	}
	w.connectToken()
	if !w.m.Connected("Dev.Example.com") || w.m.Connected("shop.other.net") {
		t.Fatal("connected domains")
	}
	wild, content, ok, err := w.m.WildcardOnly(ctx, "dev.example.com")
	if err != nil || !ok || wild != "*.example.com" || content != aroTarget {
		t.Fatalf("wildcard only: %q %q %v %v", wild, content, ok, err)
	}
	// A name with a record of its own, or outside the zones, is not.
	w.cf.addRecord(zoneID, "A", "own.example.com", "203.0.113.9")
	for _, h := range []string{"own.example.com", "shop.other.net"} {
		if _, _, ok, err := w.m.WildcardOnly(ctx, h); ok || err != nil {
			t.Fatalf("%s: %v %v", h, ok, err)
		}
	}
	// Route: NextServer's record for the name; the wildcard stays.
	if err := w.m.RouteName(ctx, "shop", "dev.example.com"); err != nil {
		t.Fatal(err)
	}
	ours := w.m.Status().TunnelID + ".cfargotunnel.com"
	if recs := w.cf.recordsNamed("dev.example.com"); len(recs) != 1 || recs[0].content != ours {
		t.Fatalf("after route %+v", recs)
	}
	if err := w.m.RouteName(ctx, "shop", "dev.example.com"); err != nil {
		t.Fatalf("route again: %v", err)
	}
	if _, _, ok, _ := w.m.WildcardOnly(ctx, "dev.example.com"); ok {
		t.Fatal("a routed name still counts as wildcard-only")
	}
	// A name with a record is never replaced.
	if err := w.m.RouteName(ctx, "shop", "own.example.com"); err == nil {
		t.Fatal("routed over an existing record")
	}
	if recs := w.cf.recordsNamed("own.example.com"); len(recs) != 1 || recs[0].typ != "A" {
		t.Fatalf("existing record changed %+v", recs)
	}
	// Unroute: only NextServer's record goes.
	if err := w.m.UnrouteName(ctx, "shop", "dev.example.com"); err != nil {
		t.Fatal(err)
	}
	if recs := w.cf.recordsNamed("dev.example.com"); len(recs) != 0 {
		t.Fatalf("after unroute %+v", recs)
	}
	if recs := w.cf.recordsNamed("*.example.com"); len(recs) != 1 || recs[0].content != aroTarget {
		t.Fatalf("wildcard changed %+v", recs)
	}
	if err := w.m.UnrouteName(ctx, "shop", "dev.example.com"); err != nil {
		t.Fatalf("unroute again: %v", err)
	}
}
