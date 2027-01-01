package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Nothing in this file runs a command either.

func TestSomeThingsAreNeverDeletedOnWindows(t *testing.T) {
	g, home, workspace := deleteWorld(t)
	for _, command := range []string{
		`rd /s /q C:\Windows`, `rd /s/q "C:\Program Files\Git"`, `del /f /q "C:\Program Files (x86)\Steam\steam.exe"`,
		`rd /s /q %SystemRoot%\System32`, `del /q C:\pagefile.sys`, `rd /s /q C:\Users`,
		`rd /s /q "%USERPROFILE%"`, `rd /s /q ` + filepath.Dir(home), `cd /d %USERPROFILE% && rd /s /q .factor`,
		`del "` + home + `\.factor\memory.db"`, `del ` + home + `\*`, `rmdir /S ` + strings.ToUpper(home),
		`powershell -NoProfile -Command "Remove-Item -Recurse -Force '` + home + `\.factor'"`,
		`powershell -ExecutionPolicy Bypass "Remove-Item $env:USERPROFILE\.factor\memory.db, a.txt"`,
		`pwsh -c "ri ~\.factor -r"`, `cmd /c "rd /s /q C:\Windows\System32"`, `rm -r /c/Windows/System32`,
		`"C:\w64devkit\bin\rm.exe" -r "` + home + `"`,
		`cd.. && del /q memory.db`, `@chdir.. & del /q memory.db`, `pushd.. && del memory.db`, `cd\ && rd /s /q Windows`,
	} {
		ctx, heard := spokenTo("voice:local")
		for range 2 { // the user's word does not change it
			if err := g.Check(ctx, command, workspace); err == nil || !strings.Contains(err.Error(), "do not delete it another way") {
				t.Errorf("%s: %v", command, err)
			}
			heard.Mark("sí, dale")
		}
	}
}

func TestADeletionOnWindowsWaitsForTheUsersWord(t *testing.T) {
	g, home, workspace := deleteWorld(t)
	photo := home + `\photos\a.jpg`
	for _, command := range []string{
		`del ` + photo, `DEL /F /Q "` + photo + `"`, `del/q ` + photo, `erase ` + photo, `@del ` + photo + ` 2>nul`,
		`if exist "` + photo + `" del "` + photo + `"`, `echo y|del ` + home + `\photos`, `del ..\..\old.log`,
		`cd/d ` + home + ` && rd /s /q photos`, `cd/d "` + home + `\photos" & del a.jpg`, `cd..\.. && del /q old.log`,
		`cd /d ` + home + `\photos && del a.jpg`, `cd ` + home + `\photos & del /q *.jpg`, `del "%USERPROFILE%\photos\*.jpg"`,
		`rd /s /q ` + home + `\photos`, `rmdir "` + home + `\photos" /s /q`,
		`rmdir "` + home + `\PowerShell" /s /q`, `rd /s /q "` + home + `\PowerShell" 2>nul`, `cd /d ` + home + `\PowerShell && del a.ps1`,
		`powershell -c "Remove-Item ` + home + `\PowerShell -Recurse -Force"`,
		`for %f in (` + home + `\photos\*.jpg) do del "%f"`, `for /r %f in (*.o) do @del %f`, `del %f%`, `del C:a.jpg`,
		`forfiles /p ` + home + `\photos /m *.jpg /c "cmd /c del @path"`,
		`powershell -Command "Remove-Item '` + photo + `'"`, `powershell Remove-Item ` + photo,
		`powershell -c "cd ` + home + `; Remove-Item old.log"`, `powershell "cd ~\photos; ri a.jpg"`, `powershell -c "rm ~/photos/a.jpg"`,
		`powershell -c "Get-ChildItem ` + home + `\photos -Filter *.jpg | Remove-Item -Force"`,
		`powershell -c "gci $env:USERPROFILE\photos | Where-Object { $_.LastWriteTime -lt (Get-Date).AddDays(-7) } | ForEach-Object { Remove-Item $_.FullName }"`,
		`powershell Get-ChildItem ` + home + `\photos ^| Remove-Item -Force`, `powershell -c "$a = @{Path='` + photo + `'}; Remove-Item @a"`,
		`cmd /v:on /c "set D=` + home + `\photos&& rd /s /q !D!"`, `for %f in (*) do (set n=%f & del "` + home + `\photos\!n!")`,
		`powershell -c "gci build; Remove-Item $x"`, `powershell -c "$list | Remove-Item"`, `powershell -c "[System.IO.File]::Delete('` + photo + `')"`,
		`python -c "import shutil; shutil.rmtree(r'` + home + `\photos')"`,
		`del "` + photo, `del ` + photo + ` ^`,
		`rm ` + photo, `bash -c "cd ~/photos && rm a.jpg"`,
		`del /s /q *.md`, `del /q skills\report\SKILL.md`, `rd /s /q .`, `del USER.md`, `del *`,
	} {
		ctx, heard := spokenTo(command) // a conversation of its own, so one yes does not cover the next
		if err := g.Check(ctx, command, workspace); err == nil || !strings.Contains(err.Error(), "has to agree") {
			t.Errorf("%s went without a word: %v", command, err)
			continue
		}
		time.Sleep(20 * time.Millisecond) // longer than a tick of the Windows clock
		heard.Mark("sí, dale")
		if err := g.Check(ctx, command, workspace); err != nil {
			t.Errorf("%s was refused after the user agreed: %v", command, err)
		}
	}
}

func TestWhatNeedsNoAskingOnWindows(t *testing.T) {
	g, home, workspace := deleteWorld(t)
	if err := os.MkdirAll(filepath.Join(workspace, "my build (1)"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{
		`rd /s /q build`, `cd.\build && del /q *.o`, `del /q build\*.o build\missing.txt`, `cd build && del /f /q *.o && dir`, `del /s /q build`, `del /s /q build\*.o`,
		`del "` + workspace + `\my build (1)\out.o"`, `del ".\my build (1)\out.o" 2>nul`, `rd /s /q "%TEMP%\x"`, `rm -r build`,
		`powershell -NoProfile -Command "Remove-Item -Recurse -Force '` + workspace + `\build' -ErrorAction SilentlyContinue"`,
		`powershell -c "Get-ChildItem '` + workspace + `\build' -Recurse -Filter *.o | Where-Object { $_.Length -gt 0 } | Remove-Item"`,
		`forfiles /p "` + workspace + `\build" /s /m *.o /d -7 /c "cmd /c del @path"`,
		`powershell Get-ChildItem build ^| Remove-Item`, `del "build\done!.txt"`, `rd /s /q build\@types`,
		`rd ` + home + `\photos`, `dir /s ` + home + `\photos`, `type ` + home + `\old.log`, `reg delete HKCU\Software\X /f`,
		`git rm --cached x`, `git commit -m "fix the del key"`, `net use X: /del`, `echo press del`, `docker run --rm alpine`, `npm run -r build`,
	} {
		ctx, _ := spokenTo("voice:local")
		if err := g.Check(ctx, command, workspace); err != nil {
			t.Errorf("%s was refused: %v", command, err)
		}
	}
}
