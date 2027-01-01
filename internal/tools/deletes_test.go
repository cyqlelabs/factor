package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Nothing in this file runs a command: every case asks the guard whether one
// would be let through.

// deleteWorld is a home folder of its own, with a workspace and a place outside
// it, neither of them scratch.
func deleteWorld(t *testing.T) (g *CommandGuard, home, workspace string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home = filepath.Join(root, "home", "ana")
	for _, name := range []string{"HOME", "USERPROFILE"} {
		t.Setenv(name, home)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, filepath.Join(root, "tmp"))
	}
	t.Setenv("FACTOR_HOME", filepath.Join(home, ".factor"))
	workspace = filepath.Join(home, ".factor", "workspace")
	for _, file := range []string{
		".cache/browser/chrome", ".cache/pip/wheel", "photos/a.jpg", "photos/b.jpg", "old.log",
		".factor/memory.db", ".factor/workspace/build/out.o", ".factor/workspace/skills/report/SKILL.md",
	} {
		path := filepath.Join(home, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if g, err = NewCommandGuard(workspace, true, nil); err != nil {
		t.Fatal(err)
	}
	return g, home, workspace
}

// spokenTo is a turn the user has just said something to.
func spokenTo(session string) (context.Context, *Heard) {
	h := &Heard{}
	h.Mark("hola")
	return WithHeard(WithToolContext(context.Background(), ToolContext{Channel: "phone", SessionKey: session}), h), h
}

func TestSomeThingsAreNeverDeleted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the paths here are a POSIX shell's")
	}
	g, home, workspace := deleteWorld(t)
	for _, command := range []string{
		"rm -r /", "rm -r /usr", "rm -r /usr/lib/modules/6.8.0", "rm /boot/vmlinuz-6.8.0", "rm -r /home/", "rm -r ~", "rm -r $HOME/", "rm -r ${HOME}", "rm -r " + filepath.Dir(home),
		"rm -r ~/.factor", "rm ~/.factor/memory.db", "cd /tmp && rm -r '" + home + "/.factor/engine'", "sudo rm -r ~/.cache /etc",
		"rm -r ~/*", "/bin/rm -r /var",
	} {
		ctx, heard := spokenTo("phone:+1")
		for range 2 { // the user's word does not change it
			if err := g.Check(ctx, command, workspace); err == nil || !strings.Contains(err.Error(), "do not delete it another way") {
				t.Errorf("%q: %v", command, err)
			}
			heard.Mark("sí, dale")
		}
	}
}

func TestADeletionWaitsForTheUsersWord(t *testing.T) {
	g, home, workspace := deleteWorld(t)
	ctx, heard := spokenTo("phone:+1")
	asks := func(command string) bool {
		err := g.Check(ctx, command, workspace)
		return err != nil && strings.Contains(err.Error(), "has to agree")
	}
	if !asks("rm -r ~/.cache/browser ~/photos 2>&1 | head -5") {
		t.Fatal("two folders outside the workspace went without a word")
	}
	// Whatever way it is put, the same turn does not get it through.
	for _, reworded := range []string{
		"rm -r ~/.cache/browser ~/photos", "rm -rf ~/.cache/browser", "find ~/.cache/browser -mindepth 1 -delete",
		"find ~/photos -name '*.jpg' -exec rm {} +", "ls ~/photos | xargs rm", "cd ~/photos && rm a.jpg b.jpg",
		"python3 -c 'import shutil; shutil.rmtree(\"" + home + "/photos\")'", "rm ~/photos/*.jpg", "rm -r $(ls -d ~/photos)",
	} {
		if !asks(reworded) {
			t.Errorf("reworded as %q it went through", reworded)
		}
	}

	if !asks("rm -r ~/.cache/browser ~/photos") {
		t.Fatal("it was not asked about again")
	}
	other, _ := spokenTo("telegram:7")
	if err := g.Check(other, "rm -r ~/photos", workspace); err == nil {
		t.Error("one conversation's question was answered in another")
	}
	time.Sleep(time.Millisecond)
	heard.Mark("sí, dale")
	if err := g.Check(ctx, "rm -r ~/.cache/browser; df -h", workspace); err != nil {
		t.Errorf("part of what the user agreed to was refused: %v", err)
	}
	if !asks("rm -r ~/.cache/browser ~/.cache/pip") {
		t.Error("the user's word covered a folder they were never told about")
	}
	if err := g.Check(ctx, "rm -r ~/.cache/browser", workspace); err != nil {
		t.Errorf("asking about more took back what was agreed: %v", err)
	}
}

func TestAFileTheUserNamedGoesAtOnce(t *testing.T) {
	g, home, workspace := deleteWorld(t)
	ctx, heard := spokenTo("phone:+1")
	if err := g.Check(ctx, "rm ~/old.log", workspace); err == nil {
		t.Error("a file nobody named went without a word")
	}
	heard.Mark("borrá bala.jpg por favor") // another file, whose name ends the same
	if err := g.Check(ctx, "rm ~/photos/a.jpg", workspace); err == nil {
		t.Error("a file went on part of another one's name")
	}
	heard.Mark("borrá photos y A.jpg por favor")
	if err := g.Check(ctx, "rm "+home+"/photos/a.jpg", workspace); err != nil {
		t.Errorf("the file the user asked for was refused: %v", err)
	}
	if err := g.Check(ctx, "rm -r ~/photos", workspace); err == nil {
		t.Error("a whole folder went on its name alone")
	}
}

func TestADeletionAfterMovingIsJudgedWhereItHappens(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the paths here are a POSIX shell's")
	}
	g, _, workspace := deleteWorld(t)
	ctx, _ := spokenTo("phone:+1")
	for _, command := range []string{
		"cd ~ && find . -name '*.jpg' -delete", "find build ~/photos -delete", "find skills -delete", "find -delete",
		"x=$(cd build && pwd); rm -r build", "rm ~/photos/$n.jpg", "rm -r $X", "rm -r build/$X/y", "cd ~ && rm -r photos", "cd ~/photos && rm -r .", "cd nowhere; rm -r build", "(cd build); rm -r build", "cd $X && rm -r build",
	} {
		if err := g.Check(ctx, command, workspace); err == nil {
			t.Errorf("%q went through", command)
		}
	}
}

func TestAnOldAgreementHasLapsed(t *testing.T) {
	g, _, workspace := deleteWorld(t)
	ctx, heard := spokenTo("phone:+1")
	_ = g.Check(ctx, "rm -r ~/photos", workspace)
	for target, at := range g.deletes.asked["phone:+1"] {
		g.deletes.asked["phone:+1"][target] = at.Add(-2 * agreementLasts)
	}
	heard.Mark("sí, dale")
	if err := g.Check(ctx, "rm -r ~/photos", workspace); err == nil {
		t.Error("an agreement from long ago still counted")
	}
}

func TestWhatNeedsNoAsking(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the paths here are a POSIX shell's")
	}
	g, _, workspace := deleteWorld(t)
	ctx, _ := spokenTo("phone:+1")
	for _, command := range []string{
		"rm -r build", "rm build/out.o missing.txt", "cd build && rm -f *.o && ls", "cd ~/.factor/workspace; rm -r build",
		"mkdir -p build && find build -mindepth 1 -delete && cd build && now=$(date) && rm -f a.o", "find ./build -name '*.o' -exec rm {} \\;",
		"mkdir -p new && cd new && for n in 1 2; do rm -f cam$n.jpg; done", "rm -f build/{a,b}.o", "rm -r $TMPDIR/x", "ls -r ~/photos",
		"npm run -r build", "echo confirm the farm", "docker run --rm alpine", "git rm --cached x",
	} {
		if strings.Contains(command, "$TMPDIR") {
			command = strings.ReplaceAll(command, "$TMPDIR", os.TempDir())
		}
		if err := g.Check(ctx, command, workspace); err != nil {
			t.Errorf("%q was refused: %v", command, err)
		}
	}
	for _, command := range []string{"rm -r skills/report", "rm -r .", "rm -r *", "rm USER.md AGENT.md"} {
		if err := g.Check(ctx, command, workspace); err == nil {
			t.Errorf("%q went through: that part of the workspace is the user's too", command)
		}
	}
}

func TestAHomeBehindALinkIsStillHome(t *testing.T) {
	g, home, workspace := deleteWorld(t)
	link := filepath.Join(filepath.Dir(filepath.Dir(home)), "ana")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	t.Setenv("FACTOR_HOME", filepath.Join(link, ".factor"))
	ctx, _ := spokenTo("phone:+1")
	for _, command := range []string{"rm -r ~/.factor", "rm " + home + "/.factor/memory.db"} {
		if err := g.Check(ctx, command, workspace); err == nil || !strings.Contains(err.Error(), "what you run on") {
			t.Errorf("%q: %v", command, err)
		}
	}
	if err := g.Check(ctx, "rm -r ~/.factor/workspace/build", workspace); err != nil {
		t.Errorf("the agent's own work: %v", err)
	}
}

func TestNobodyToAskMeansNothingIsDeleted(t *testing.T) {
	g, _, workspace := deleteWorld(t)
	for range 2 {
		if err := g.Check(context.Background(), "rm -r ~/photos", workspace); err == nil || !strings.Contains(err.Error(), "nobody can be asked") {
			t.Fatalf("unattended: %v", err)
		}
	}
}

func TestWhatAProgramIsUsingIsNotDeleted(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux says what other programs hold")
	}
	g, home, workspace := deleteWorld(t)
	held, err := os.Open(filepath.Join(home, ".cache/browser/chrome"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, _ := spokenTo("phone:+1")
	if err := g.Check(ctx, "rm -r ~/.cache", workspace); err == nil || !strings.Contains(err.Error(), "is in use") {
		t.Errorf("a folder with an open file in it: %v", err)
	}
	_ = held.Close()
	if err := g.Check(ctx, "rm -r ~/.cache", workspace); err == nil || strings.Contains(err.Error(), "is in use") {
		t.Errorf("once closed: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if usedBy(filepath.Dir(exe)) == "" {
		t.Error("the program running this test was not seen using its own folder")
	}
}
