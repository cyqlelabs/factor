package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// The root and the request have to be spelled the same way before they can be
// compared. A request is always resolved; a root that was not is how a guard
// refuses every path in its own workspace.
func TestGuardResolvesItsOwnRoot(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "workspace")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(real, "notes.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	g := NewPathGuard(link, true, false, nil)
	if _, err := g.CheckRead(context.Background(), filepath.Join(link, "notes.md")); err != nil {
		t.Fatalf("a file in the workspace was refused: %v", err)
	}
	if _, err := g.CheckWrite(context.Background(), "new.md"); err != nil {
		t.Fatalf("a workspace-relative write was refused: %v", err)
	}
}

// An allow_paths entry gets the same treatment: on macOS every /tmp path
// resolves to /private/tmp, so an unresolved entry there allows nothing.
func TestGuardResolvesAllowPaths(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "shared")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(real, "data.csv"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	g := NewPathGuard(t.TempDir(), true, false, []string{link})
	if _, err := g.CheckRead(context.Background(), filepath.Join(link, "data.csv")); err != nil {
		t.Fatalf("an allowed path was refused: %v", err)
	}
}

// A workspace that does not exist yet is still the root, and a guard must not
// refuse the very writes that would create it.
func TestGuardAcceptsARootThatIsNotThereYet(t *testing.T) {
	root := filepath.Join(t.TempDir(), "not", "made", "yet")
	g := NewPathGuard(root, true, false, nil)
	if _, err := g.CheckWrite(context.Background(), filepath.Join(root, "AGENT.md")); err != nil {
		t.Fatalf("writing into a workspace about to be created was refused: %v", err)
	}
	if _, err := g.CheckWrite(context.Background(), filepath.Join(t.TempDir(), "elsewhere.md")); err == nil {
		t.Fatal("a write outside it should still be refused")
	}
}

func TestUnderFoldsCaseOnlyWhereTheFilesystemDoes(t *testing.T) {
	old := caseFolding
	t.Cleanup(func() { caseFolding = old })

	root := filepath.Join(string(filepath.Separator), "Users", "Nico", "ws")
	inner := filepath.Join(root, "notes.md")
	shouted := filepath.Join(string(filepath.Separator), "users", "nico", "WS", "notes.md")

	caseFolding = true
	if !under(inner, root) || !under(shouted, root) {
		t.Error("a case-insensitive filesystem hands back one file for both spellings")
	}
	caseFolding = false
	if !under(inner, root) || under(shouted, root) {
		t.Error("a case-sensitive filesystem has two different paths here")
	}
	if under(inner, "") {
		t.Error("an empty root contains nothing")
	}
	if under(filepath.Join(string(filepath.Separator), "Users", "Nico", "ws-other"), root) {
		t.Error("a sibling whose name starts the same is not inside")
	}
}

// A turn for an outside agent reads in the folders it was given and nowhere else,
// whatever this Factor may read, and writes nowhere.
func TestATurnLimitedToFolders(t *testing.T) {
	workspace, reports, other := t.TempDir(), t.TempDir(), t.TempDir()
	g := NewPathGuard(workspace, true, true, []string{other})
	folder, err := g.Folder(reports)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "a.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	inside, outside := filepath.Join(reports, "a.txt"), filepath.Join(other, "a.txt")
	allowed := func(ctx context.Context, path string) bool { _, err := g.CheckRead(ctx, path); return err == nil }

	ctx := WithFolders(context.Background(), func() []string { return []string{folder} })
	if !allowed(ctx, inside) || !allowed(ctx, reports) {
		t.Error("its own folder was refused")
	}
	up := filepath.Join(reports, "..", filepath.Base(other), "a.txt")
	for _, path := range []string{outside, up, "notes.md", workspace, reports + "-2"} {
		if allowed(ctx, path) {
			t.Errorf("%s was let through", path)
		}
	}
	if link := filepath.Join(reports, "link"); os.Symlink(other, link) == nil && allowed(ctx, filepath.Join(link, "a.txt")) {
		t.Error("a link out of the folder was followed")
	}
	if _, err := g.CheckWrite(ctx, inside); err == nil {
		t.Error("it may write in its folder")
	}
	none := WithFolders(context.Background(), func() []string { return nil })
	if _, err := g.CheckWrite(none, "notes.md"); allowed(none, "notes.md") || allowed(none, inside) || err == nil {
		t.Error("a turn with no folders reaches files")
	}
	if !allowed(context.Background(), outside) {
		t.Error("the limit outlived its turn")
	}
	for _, path := range []string{outside, filepath.Join(reports, "missing"), ""} {
		if _, err := g.Folder(path); err == nil {
			t.Errorf("%q passes for a folder", path)
		}
	}
	root := filepath.VolumeName(workspace) + string(filepath.Separator)
	for _, tc := range []struct {
		a, b string
		want bool
	}{{reports, reports, true}, {filepath.Dir(reports), reports, true}, {inside, reports, true}, {reports, other, false}, {root, reports, true}} {
		if got := Overlap(tc.a, tc.b); got != tc.want {
			t.Errorf("Overlap(%s, %s) = %v", tc.a, tc.b, got)
		}
	}
}
