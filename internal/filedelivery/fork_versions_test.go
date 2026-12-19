package filedelivery

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestForkCopiesOnlyAvailableVersionOfSamePath(t *testing.T) {
	ctx := context.Background()
	src, dst := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "artifacts"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(src, "artifacts", "report.txt")
	loc, err := ArtifactLocator("artifacts/report.txt")
	if err != nil {
		t.Fatal(err)
	}
	versions := make([]message.DeliveredFile, 2)
	for i, text := range []string{"first", "second"} {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		versions[i], err = Inspect(ctx, loc, src, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := CopyArtifacts(ctx, versions, src, dst); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(ctx, versions[0], dst); err == nil {
		t.Fatal("overwritten version became available")
	}
	if _, err := Verify(ctx, versions[1], dst); err != nil {
		t.Fatal(err)
	}
}

func TestForkCopiesArtifactThroughAbsoluteSymlinkInsideRoot(t *testing.T) {
	ctx := context.Background()
	src, dst := t.TempDir(), t.TempDir()
	artifactRoot := filepath.Join(src, "artifacts")
	if err := os.Mkdir(artifactRoot, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(artifactRoot, "target.txt")
	if err := os.WriteFile(target, []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(artifactRoot, "alias.txt")
	if err := os.Symlink(target, alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation requires privileges on windows: %v", err)
		}
		t.Fatalf("create artifact symlink: %v", err)
	}
	locator, err := ArtifactLocator("artifacts/alias.txt")
	if err != nil {
		t.Fatal(err)
	}
	version, err := Inspect(ctx, locator, src, nil)
	if err != nil {
		t.Fatalf("inspect root-contained absolute symlink: %v", err)
	}
	if err := CopyArtifacts(ctx, []message.DeliveredFile{version}, src, dst); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(ctx, version, dst); err != nil {
		t.Fatalf("forked symlink artifact did not verify: %v", err)
	}
}

func TestArtifactAbsoluteSymlinkCannotEscapeRoot(t *testing.T) {
	src, outside := t.TempDir(), t.TempDir()
	artifactRoot := filepath.Join(src, "artifacts")
	if err := os.Mkdir(artifactRoot, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(target, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(artifactRoot, "escape.txt")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation requires privileges on windows: %v", err)
		}
		t.Fatalf("create escaping artifact symlink: %v", err)
	}
	locator, err := ArtifactLocator("artifacts/escape.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(context.Background(), locator, src, nil); err == nil {
		t.Fatal("artifact symlink escaping the root was accepted")
	}
}
