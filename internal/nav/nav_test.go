package nav_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rishi-sangare/sleuth/internal/nav"
	"github.com/rishi-sangare/sleuth/internal/scipload"
	"github.com/rishi-sangare/sleuth/internal/store"
	"github.com/scip-code/scip/bindings/go/scip"
	"google.golang.org/protobuf/proto"
)

// testDB connects to Postgres and gives the test its own empty schema, so
// tests never touch real data and can run in parallel. Skips if no database.
func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	url := store.URL()
	admin, err := pgxpool.New(ctx, url)
	if err != nil || admin.Ping(ctx) != nil {
		t.Skipf("no Postgres at %s (start the sleuth-pg container to run this test)", url)
	}
	schema := fmt.Sprintf("test_%d", rand.Int63())
	if _, err := admin.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm; CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(context.Background(), `DROP SCHEMA `+schema+` CASCADE`)
		admin.Close()
	})
	cfg, _ := pgxpool.ParseConfig(url)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// Apply the schema through this pool so the tables land in the test schema.
	if err := applySchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

func applySchema(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, store.Schema)
	return err
}

// Symbols used below. "lib" defines Thing.Do at v1.0.0; "app" uses it through
// a different version, the way cli uses a cobra release.
const (
	libDo  = "scip-go gomod example.com/lib v1.0.0 `example.com/lib`/Thing#Do()."
	appDo  = "scip-go gomod example.com/lib v2.0.0 `example.com/lib`/Thing#Do()."
	appRun = "scip-go gomod example.com/app v0.1.0 `example.com/app`/run()."
)

func rng(l, c1, c2 int32) []int32 { return []int32{l, c1, c2} } // same-line range, 0-based

func marshal(t *testing.T, docs ...*scip.Document) *bytes.Reader {
	t.Helper()
	b, err := proto.Marshal(&scip.Index{
		Metadata:  &scip.Metadata{ProjectRoot: "file:///x", ToolInfo: &scip.ToolInfo{Name: "test"}},
		Documents: docs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b)
}

func load(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	lib := marshal(t, &scip.Document{
		RelativePath: "thing.go", Language: "go",
		Symbols: []*scip.SymbolInformation{{Symbol: libDo, DisplayName: "Do", Kind: scip.SymbolInformation_Method, Documentation: []string{"Do does it."}}},
		Occurrences: []*scip.Occurrence{
			{Range: rng(9, 16, 18), Symbol: libDo, SymbolRoles: int32(scip.SymbolRole_Definition), EnclosingRange: []int32{9, 0, 14, 1}},
		},
	})
	if _, err := scipload.Load(ctx, pool, scipload.Repo{Name: "lib", Tag: "v1.0.0", Commit: "aaa"}, lib); err != nil {
		t.Fatal(err)
	}
	app := marshal(t,
		&scip.Document{
			RelativePath: "main.go", Language: "go",
			Occurrences: []*scip.Occurrence{
				{Range: rng(4, 5, 8), Symbol: appRun, SymbolRoles: int32(scip.SymbolRole_Definition)},
				{Range: rng(5, 1, 2), Symbol: "local 0", SymbolRoles: int32(scip.SymbolRole_Definition)},
				{Range: rng(6, 3, 5), Symbol: appDo}, // t.Do() on line 7 (1-based), columns 4-5
			},
		},
		&scip.Document{
			RelativePath: "vendor/example.com/lib/thing.go", Language: "go",
			// The newer typed_range field, as scip-go writes it. The loader
			// must read both forms (it once read only the old one and stored
			// zero occurrences).
			Occurrences: []*scip.Occurrence{{TypedRange: scip.NewRangeUnchecked(rng(20, 2, 4)).AsTypedRange(), Symbol: appDo}},
		},
	)
	if _, err := scipload.Load(ctx, pool, scipload.Repo{Name: "app", Tag: "v0.1.0", Commit: "bbb"}, app); err != nil {
		t.Fatal(err)
	}
}

func TestCrossRepoDefinition(t *testing.T) {
	pool := testDB(t)
	load(t, pool)
	n := &nav.Nav{DB: pool}
	// Click on "Do" in app/main.go line 7, column 5 (1-based).
	def, err := n.DefinitionAt(context.Background(), "app", "main.go", 7, 5)
	if err != nil {
		t.Fatal(err)
	}
	if def.Symbol.Name != "Do" || len(def.Locations) != 1 {
		t.Fatalf("got %+v", def)
	}
	got := def.Locations[0]
	if got.Repo != "lib" || got.Path != "thing.go" || got.Line != 10 || got.BodyStart != 10 || got.BodyEnd != 15 {
		t.Fatalf("definition = %+v, want lib/thing.go:10 with body 10-15", got)
	}
}

func TestCrossRepoReferencesSkipVendor(t *testing.T) {
	pool := testDB(t)
	load(t, pool)
	n := &nav.Nav{DB: pool}
	ctx := context.Background()
	refs, err := n.ReferencesAt(ctx, "lib", "thing.go", 10, 17, nav.RefOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if refs.Total != 1 || refs.Locations[0].String() != "app/main.go:7:4" {
		t.Fatalf("refs = %+v", refs)
	}
	withVendor, _ := n.ReferencesAt(ctx, "lib", "thing.go", 10, 17, nav.RefOptions{IncludeVendor: true})
	if withVendor.Total != 2 {
		t.Fatalf("with vendor total = %d, want 2", withVendor.Total)
	}
}

func TestDefinitionsByName(t *testing.T) {
	pool := testDB(t)
	load(t, pool)
	n := &nav.Nav{DB: pool}
	defs, err := n.DefinitionsByName(context.Background(), "Do", "", "method", 5)
	if err != nil || len(defs) != 1 || defs[0].Symbol.Documentation != "Do does it." {
		t.Fatalf("defs = %+v err = %v", defs, err)
	}
	if _, err := n.DefinitionsByName(context.Background(), "Nope", "", "", 5); !errors.Is(err, nav.ErrNoSymbol) {
		t.Fatalf("want ErrNoSymbol, got %v", err)
	}
}

func TestNoSymbolAtBlankPosition(t *testing.T) {
	pool := testDB(t)
	load(t, pool)
	n := &nav.Nav{DB: pool}
	if _, err := n.DefinitionAt(context.Background(), "app", "main.go", 1, 1); !errors.Is(err, nav.ErrNoSymbol) {
		t.Fatalf("want ErrNoSymbol, got %v", err)
	}
}

func TestReloadReplacesRepo(t *testing.T) {
	pool := testDB(t)
	load(t, pool)
	load(t, pool) // loading twice must not duplicate anything
	var n int
	pool.QueryRow(context.Background(), `SELECT count(*) FROM occurrences`).Scan(&n)
	if n != 5 {
		t.Fatalf("occurrences = %d after reload, want 5", n)
	}
}

func TestMain(m *testing.M) { os.Exit(m.Run()) }
