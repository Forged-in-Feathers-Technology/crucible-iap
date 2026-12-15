// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/storage"
	"github.com/ponack/crucible-iap/internal/testutil"
)

type legacyTestReader struct {
	objects map[string][]byte
	err     error
	at      time.Time
}

func (r *legacyTestReader) ReadLegacyPulumi(_ context.Context, key string, _ int64) (*storage.LegacyPulumiObject, error) {
	if r.err != nil {
		return nil, r.err
	}
	data, ok := r.objects[key]
	if !ok {
		return nil, nil
	}
	at := r.at
	if at.IsZero() {
		at = time.Now()
	}
	return &storage.LegacyPulumiObject{Data: data, LastModified: at, ETag: "etag"}, nil
}

func legacyLatest(project, name string) string {
	return fmt.Sprintf(`{"secrets_providers":{"type":"passphrase","state":{"salt":"v1:x"}},`+
		`"resources":[{"urn":"urn:pulumi:%s::%s::t:m:R::a"}]}`, name, project)
}

func legacyFile(ref, latest string) []byte {
	return fmt.Appendf(nil, `{"version":3,"checkpoint":{"stack":%q,"latest":%s}}`, ref, latest)
}

func gzipped(t *testing.T, data []byte) []byte {
	t.Helper()
	out, err := compressDeployment(data)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLegacyPulumiDecode(t *testing.T) {
	good := legacyLatest("project", "stack")
	for _, c := range []struct {
		name string
		data []byte
		gz   bool
		ok   bool
	}{
		{"short reference", legacyFile("stack", good), false, true},
		{"scoped reference", legacyFile("organization/project/stack", good), false, true},
		{"gzip", gzipped(t, legacyFile("stack", good)), true, true},
		{"empty latest", legacyFile("stack", `{}`), false, true},
		{"null latest", legacyFile("stack", `null`), false, false},
		{"wrong project reference", legacyFile("organization/other/stack", good), false, false},
		{"wrong project URN", legacyFile("stack", legacyLatest("other", "stack")), false, false},
		{"wrong stack URN", legacyFile("stack", legacyLatest("project", "other")), false, false},
		{"pending without type", legacyFile("stack",
			`{"pending_operations":[{"resource":{"urn":"urn:pulumi:stack::project::t::a"}}]}`), false, false},
		{"unsupported secrets", legacyFile("stack", `{"secrets_providers":{"type":"service"}}`), false, false},
		{"not gzip", legacyFile("stack", good), true, false},
		{"oversized expansion", gzipped(t, bytes.Repeat([]byte{' '}, maxBodyBytes+1)), true, false},
		{"malformed", []byte(`{`), false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _, _, err := decodeLegacy(c.data, c.gz, "project", "stack")
			if (err == nil) != c.ok {
				t.Fatalf("ok=%v, err=%v", c.ok, err)
			}
		})
	}
}

func TestLegacyPulumiExamine(t *testing.T) {
	scoped := ".pulumi/stacks/project/stack.json"
	for _, c := range []struct {
		name   string
		reader *legacyTestReader
		want   []string
	}{
		{"absent", &legacyTestReader{}, []string{"absent", "absent", "absent", "absent"}},
		{"eligible", &legacyTestReader{objects: map[string][]byte{scoped: legacyFile("stack", `{}`)}},
			[]string{"eligible", "absent", "absent", "absent"}},
		{"oversized", &legacyTestReader{err: storage.ErrLegacyPulumiTooLarge},
			[]string{"corrupt", "corrupt", "corrupt", "corrupt"}},
		{"denied", &legacyTestReader{err: errors.New("denied")},
			[]string{"unavailable", "unavailable", "unavailable", "unavailable"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := NewLegacyAdopter(nil, c.reader).examine(context.Background(), "project", "stack", "")
			if err != nil || len(got) != len(c.want) {
				t.Fatalf("%d candidates, err=%v", len(got), err)
			}
			for i, want := range c.want {
				if got[i].Disposition != want {
					t.Errorf("%s: %s, want %s", got[i].Key, got[i].Disposition, want)
				}
			}
		})
	}
	for _, bad := range []string{"", ".", "..", "a/b", "a%2Fb"} {
		if _, err := NewLegacyAdopter(nil, &legacyTestReader{}).examine(context.Background(), "project", bad, ""); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
}

// adoption is a fixture whose router reads from a controllable legacy store.
type adoption struct {
	fixture
	reader     *legacyTestReader
	adopter    *LegacyAdopter
	name, path string
}

func newAdoption(t *testing.T) adoption {
	t.Helper()
	f := newFixture(t, false)
	a := adoption{fixture: f, reader: &legacyTestReader{objects: map[string][]byte{}, at: time.Now()}, name: "crucible-" + f.job.StackID}
	a.e = echo.New()
	a.adopter = NewLegacyAdopter(f.pool, a.reader)
	NewHandler(f.pool, testSecret, a.adopter).Register(a.e.Group(RoutePrefix))
	a.path = RoutePrefix + "/api/stacks/crucible/project/" + a.name
	return a
}

func (a adoption) key(name string) string { return ".pulumi/stacks/project/" + name + ".json" }

func (a adoption) put(name string) {
	a.reader.objects[a.key(name)] = legacyFile(name, legacyLatest("project", name))
}

func (a adoption) priorRun(t *testing.T, at time.Time) {
	t.Helper()
	run := testutil.InsertRun(t, a.pool, a.job.StackID, "finished", "tracked")
	if _, err := a.pool.Exec(context.Background(),
		`UPDATE runs SET started_at = $2, finished_at = $2 WHERE id = $1`, run, at); err != nil {
		t.Fatal(err)
	}
}

func (a adoption) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := a.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (a adoption) init(t *testing.T) int {
	t.Helper()
	path := RoutePrefix + "/api/stacks/crucible/project"
	return a.do(t, http.MethodPost, path, fmt.Sprintf(`{"stackName":%q}`, a.name)).Code
}

func (a adoption) get(t *testing.T) int {
	t.Helper()
	return a.do(t, http.MethodGet, a.path, "").Code
}

func (a adoption) stored(t *testing.T) (source string, revision int64) {
	t.Helper()
	_ = a.pool.QueryRow(context.Background(), `SELECT source, revision FROM pulumi_states WHERE stack_id = $1`,
		a.job.StackID).Scan(&source, &revision)
	return source, revision
}

func TestLegacyPulumiAdoption(t *testing.T) {
	a := newAdoption(t)
	a.put(a.name)
	original := bytes.Clone(a.reader.objects[a.key(a.name)])

	var wg sync.WaitGroup
	codes := make(chan int, 4)
	for range 4 {
		wg.Go(func() { codes <- a.get(t) })
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Fatalf("concurrent get: %d", code)
		}
	}
	if source, revision := a.stored(t); source != "adopted" || revision != 1 {
		t.Fatalf("stored %q revision %d", source, revision)
	}
	got, err := Store{pool: a.pool}.Export(context.Background(), a.job.StackID)
	if err != nil || string(got) != legacyLatest("project", a.name) {
		t.Fatalf("export %s, err=%v", got, err)
	}
	if !bytes.Equal(original, a.reader.objects[a.key(a.name)]) {
		t.Fatal("legacy object modified")
	}

	// The committed copy stays authoritative whatever the old store does next.
	a.reader.err = errors.New("gone")
	if code := a.get(t); code != http.StatusOK {
		t.Fatalf("get after adoption: %d", code)
	}
	if code := a.init(t); code != http.StatusConflict {
		t.Fatalf("init after adoption: %d", code)
	}
}

func TestLegacyPulumiRefusals(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(*testing.T, *adoption)
		want  int
	}{
		{"custom name", func(t *testing.T, a *adoption) {
			a.put("shared")
			a.name, a.path = "shared", RoutePrefix+"/api/stacks/crucible/project/shared"
		}, http.StatusConflict},
		{"second candidate", func(_ *testing.T, a *adoption) {
			a.put(a.name)
			a.reader.objects[".pulumi/stacks/"+a.name+".json"] = a.reader.objects[a.key(a.name)]
		}, http.StatusConflict},
		{"stale", func(t *testing.T, a *adoption) {
			a.put(a.name)
			a.reader.at = time.Now().Add(-48 * time.Hour)
			a.priorRun(t, time.Now().Add(-time.Hour))
		}, http.StatusConflict},
		{"external backend", func(t *testing.T, a *adoption) {
			a.put(a.name)
			a.exec(t, `UPDATE stacks SET pulumi_external_backend_at = now() WHERE id = $1`, a.job.StackID)
		}, http.StatusConflict},
		{"corrupt", func(_ *testing.T, a *adoption) { a.reader.objects[a.key(a.name)] = []byte(`{`) }, http.StatusConflict},
		{"unavailable", func(_ *testing.T, a *adoption) { a.reader.err = errors.New("denied") }, http.StatusServiceUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newAdoption(t)
			c.setup(t, &a)
			assertPulumiError(t, a.do(t, http.MethodGet, a.path, ""), c.want)
			if code := a.init(t); code != c.want {
				t.Fatalf("direct init: %d, want %d", code, c.want)
			}
			if source, _ := a.stored(t); source != "" {
				t.Fatalf("state written: %s", source)
			}
		})
	}
}

func TestLegacyPulumiClaimedObject(t *testing.T) {
	a, other := newAdoption(t), newAdoption(t)
	a.put(a.name)
	other.exec(t, `INSERT INTO pulumi_states (stack_id, former_stack_id, org_id, project, name, adopted_from)
		SELECT id, id, org_id, 'project', 'other', $2 FROM stacks WHERE id = $1`, other.job.StackID, a.key(a.name))
	assertPulumiError(t, a.do(t, http.MethodGet, a.path, ""), http.StatusConflict)
}

func TestPulumiMissingState(t *testing.T) {
	a := newAdoption(t)
	if get, init := a.get(t), a.init(t); get != http.StatusNotFound || init != http.StatusOK {
		t.Fatalf("new stack: get %d init %d", get, init)
	}
	if code := a.get(t); code != http.StatusOK {
		t.Fatalf("repeat preview: %d", code)
	}

	used := newAdoption(t)
	used.priorRun(t, time.Now().Add(-time.Hour))
	assertPulumiError(t, used.do(t, http.MethodGet, used.path, ""), http.StatusConflict)
	if code := used.init(t); code != http.StatusConflict {
		t.Fatalf("init with history: %d", code)
	}
	// A marker without a reviewed decision authorizes nothing.
	used.exec(t, `UPDATE stacks SET pulumi_start_empty_at = now() WHERE id = $1`, used.job.StackID)
	if code := used.init(t); code != http.StatusConflict {
		t.Fatalf("init with bare marker: %d", code)
	}
}
