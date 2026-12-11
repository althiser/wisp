package github

import (
	"context"
	"sort"
	"testing"
	"time"
)

func TestCompareTagNames(t *testing.T) {
	names := []string{"v1.9.0", "v1.10.0", "v1.10.0-rc.2", "v1.10.0-rc.10", "v2", "v1.2", "release-3"}
	sort.Slice(names, func(i, j int) bool { return CompareTagNames(names[i], names[j]) < 0 })
	want := []string{"v1.2", "v1.9.0", "v1.10.0-rc.2", "v1.10.0-rc.10", "v1.10.0", "v2", "release-3"}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("order %v, want %v", names, want)
		}
	}
	for p, ok := range map[string]bool{"v*": true, "release-*": true, "v[0-9]*": true, "": false, "a b": false, "v[": false, "../x": false, "/v*": false} {
		if ValidTagPattern(p) != ok {
			t.Errorf("ValidTagPattern(%q) != %v", p, ok)
		}
	}
	if !MatchTag("v*", "v1.2.3") || MatchTag("v*", "release-1") || !MatchTag("release-*", "release-2026-11") {
		t.Error("MatchTag")
	}
}

func TestTagsNewestFirstAndETag(t *testing.T) {
	r := newRig(t, nil)
	c1 := r.gh.AddRepo("octo", "shop", "main", true, 1, map[string]string{"a": "1"})
	c2 := r.gh.Push("octo", "shop", "main", "two", map[string]string{"a": "2"})
	c3 := r.gh.Push("octo", "shop", "main", "three", map[string]string{"a": "3"})
	base := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	r.gh.SetCommitTime(c1.SHA, base)
	r.gh.SetCommitTime(c2.SHA, base.Add(time.Hour))
	r.gh.SetCommitTime(c3.SHA, base.Add(time.Hour)) // same date as c2: the name decides
	r.gh.Tag("octo", "shop", "v1.9.0", c1.SHA, false)
	r.gh.Tag("octo", "shop", "v1.10.0", c2.SHA, true)
	r.gh.Tag("octo", "shop", "v1.2.0", c3.SHA, false)
	r.gh.Tag("octo", "shop", "nightly", c3.SHA, false)
	r.connectApp()
	ctx := context.Background()
	l, err := r.m.WatchTags(ctx, "octo", "shop", "v*", "")
	if err != nil || l.NotModified || l.ETag == "" {
		t.Fatalf("tags %+v %v", l, err)
	}
	var got []string
	for _, tg := range l.Tags {
		got = append(got, tg.Name)
	}
	if len(got) != 3 || got[0] != "v1.10.0" || got[1] != "v1.2.0" || got[2] != "v1.9.0" || l.Tags[0].SHA != c2.SHA {
		t.Fatalf("order %v (%+v)", got, l.Tags)
	}
	// Unchanged: a 304, which costs nothing.
	before := r.gh.RateRemaining
	for i := 0; i < 3; i++ {
		l2, err := r.m.WatchTags(ctx, "octo", "shop", "v*", l.ETag)
		if err != nil || !l2.NotModified {
			t.Fatalf("conditional %+v %v", l2, err)
		}
	}
	if r.gh.RateRemaining != before {
		t.Fatalf("304s cost %d requests", before-r.gh.RateRemaining)
	}
	// A non-matching tag changes the list (one request) but not the newest.
	r.gh.Tag("octo", "shop", "nightly-2", c3.SHA, false)
	l3, err := r.m.WatchTags(ctx, "octo", "shop", "v*", l.ETag)
	if err != nil || (!l3.NotModified && l3.Tags[0].Name != "v1.10.0") {
		t.Fatalf("after a non-matching tag %+v %v", l3, err)
	}
	// Known tags are not looked up again.
	c4 := r.gh.Push("octo", "shop", "main", "four", map[string]string{"a": "4"})
	r.gh.SetCommitTime(c4.SHA, base.Add(3*time.Hour))
	r.gh.Tag("octo", "shop", "v2.0.0", c4.SHA, true)
	before = r.gh.RateRemaining
	l4, err := r.m.WatchTags(ctx, "octo", "shop", "v*", l.ETag)
	if err != nil || l4.NotModified || l4.Tags[0].Name != "v2.0.0" || l4.Tags[0].SHA != c4.SHA {
		t.Fatalf("new tag %+v %v", l4, err)
	}
	if n := before - r.gh.RateRemaining; n != 2 {
		t.Errorf("a new tag cost %d requests, want 2 (the list and its commit)", n)
	}
	// Anonymous listing of a public repo for the preview.
	r2 := newRig(t, nil)
	r2.gh.AddRepo("octo", "open", "main", false, 0, map[string]string{"a": "1"})
	r2.gh.Tag("octo", "open", "release-1", r2.gh.Head("octo", "open", "main").SHA, false)
	if l, err := r2.m.Tags(ctx, "octo", "open", "release-*", ""); err != nil || len(l.Tags) != 1 {
		t.Fatalf("anonymous %+v %v", l, err)
	}
	if _, err := r2.m.Tags(ctx, "octo", "open", "a b", ""); err == nil {
		t.Fatal("bad pattern accepted")
	}
}
