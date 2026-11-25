package retrieve

import "testing"

func TestFuseRewardsAgreement(t *testing.T) {
	kw := []Hit{{Repo: "r", Path: "a.go"}, {Repo: "r", Path: "b.go"}, {Repo: "r", Path: "c.go"}}
	dn := []Hit{{Repo: "r", Path: "c.go", Chunks: []ChunkHit{{Name: "F"}}}, {Repo: "r", Path: "d.go"}}
	got := Fuse(kw, dn)
	// c.go is 3rd in one list and 1st in the other: it should beat a.go,
	// which is 1st in only one list.
	if got[0].Path != "c.go" {
		t.Fatalf("order = %v", paths(got))
	}
	if len(got[0].Chunks) != 1 {
		t.Fatal("dense chunk info should survive the merge")
	}
	if len(got) != 4 {
		t.Fatalf("want 4 distinct files, got %v", paths(got))
	}
}

func TestFuseSingleListKeepsOrder(t *testing.T) {
	l := []Hit{{Repo: "r", Path: "x"}, {Repo: "r", Path: "y"}, {Repo: "r", Path: "z"}}
	if p := paths(Fuse(l)); p[0] != "x" || p[1] != "y" || p[2] != "z" {
		t.Fatalf("order = %v", p)
	}
}

func paths(h []Hit) []string {
	var out []string
	for _, x := range h {
		out = append(out, x.Path)
	}
	return out
}
