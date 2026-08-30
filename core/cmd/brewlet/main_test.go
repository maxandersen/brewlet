package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/brewlet/brewlet/internal/artifact"
)

func TestManagedDependencyBundleCLIFlow(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "oci")
	dependency := []byte("approved dependency")
	layer := filepath.Join(dir, "dependencies.tar")
	writeCLITar(t, layer, "approved.jar", dependency)
	lockPath := filepath.Join(dir, "dependency-lock.json")
	privateKey := filepath.Join(dir, "signing-key.pem")
	publicKey := filepath.Join(dir, "signing-key.pub.pem")
	if err := artifact.GenerateECDSAKeyPair(privateKey, publicKey); err != nil {
		t.Fatal(err)
	}
	lock := artifact.DependencyLock{
		SchemaVersion: 1,
		Artifacts: []artifact.DependencyLockEntry{{
			GroupID: "com.example", ArtifactID: "approved", Version: "1.0.0",
			Type: "jar", Scope: "runtime", FileName: "approved.jar", SHA256: sha256Hex(dependency),
		}},
	}
	lockRaw, err := json.Marshal(lock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, lockRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := cmdDependencyBundle([]string{
		layer, "platform/approved:1",
		"--store", store,
		"--name", "approved",
		"--version", "1",
		"--source-bom", "com.example:approved-bom:1",
		"--lock", lockPath,
		"--compatible-jdks", "21,25",
		"--signing-key", privateKey,
		"--signer-identity", "test-builder",
	}); err != nil {
		t.Fatalf("cmdDependencyBundle: %v", err)
	}

	jar := filepath.Join(dir, "orders.jar")
	writeCLIZip(t, jar, "com/example/Orders.class")
	if err := cmdPush([]string{
		jar, "apps/orders:1",
		"--store", store,
		"--dependency-bundle", "platform/approved:1",
		"--dependency-lock", lockPath,
		"--trusted-public-key", publicKey,
		"--trusted-signer-identity", "test-builder",
		"--signing-key", privateKey,
		"--builder-identity", "test-builder",
		"--main-class", "com.example.Orders",
	}); err != nil {
		t.Fatalf("cmdPush: %v", err)
	}

	manifest, _, err := (artifact.Store{Root: store}).ResolveManifestByRef("apps/orders:1")
	if err != nil {
		t.Fatal(err)
	}
	evidence, ok, err := manifest.ManagedDependencyEvidence()
	if err != nil || !ok {
		t.Fatalf("managed evidence: ok=%v err=%v", ok, err)
	}
	if evidence.SourceBOM != "com.example:approved-bom:1" {
		t.Fatalf("sourceBom = %q", evidence.SourceBOM)
	}
	imageDesc, err := (artifact.Store{Root: store}).DescriptorByRef("apps/orders:1")
	if err != nil {
		t.Fatal(err)
	}
	key, err := artifact.LoadECDSAPublicKey(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (artifact.Store{Root: store}).VerifyManagedAttestation(imageDesc, key, "test-builder"); err != nil {
		t.Fatalf("VerifyManagedAttestation: %v", err)
	}
}

func TestManagedDependencyBundleRejectsFatJar(t *testing.T) {
	dir := t.TempDir()
	jar := filepath.Join(dir, "fat.jar")
	writeCLIZip(t, jar, "BOOT-INF/lib/dependency.jar")
	err := cmdPush([]string{
		jar, "apps/fat:1",
		"--store", filepath.Join(dir, "missing-store"),
		"--dependency-bundle", "platform/approved:1",
		"--dependency-lock", filepath.Join(dir, "dependency-lock.json"),
		"--main-class", "com.example.Main",
	})
	if err == nil {
		t.Fatal("expected fat JAR rejection")
	}
}

func TestParseJDKFeaturesRejectsPartialInteger(t *testing.T) {
	if _, err := parseJDKFeatures("21x"); err == nil {
		t.Fatal("expected invalid JDK feature")
	}
}

func writeCLITar(t *testing.T, path, name string, content []byte) {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buffer.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeCLIZip(t *testing.T, path, name string) {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	entry, err := writer.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write([]byte("content")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buffer.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// ---- jbang-push helper tests ----

func TestReadJarMainClass(t *testing.T) {
	dir := t.TempDir()
	jarPath := filepath.Join(dir, "app.jar")

	// Write a JAR with a Main-Class manifest entry.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	mf, err := zw.Create("META-INF/MANIFEST.MF")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mf.Write([]byte("Manifest-Version: 1.0\r\nMain-Class: com.example.App\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jarPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := readJarMainClass(jarPath)
	if err != nil {
		t.Fatalf("readJarMainClass: %v", err)
	}
	if got != "com.example.App" {
		t.Errorf("got %q, want \"com.example.App\"", got)
	}
}

func TestReadJarMainClassAbsent(t *testing.T) {
	dir := t.TempDir()
	jarPath := filepath.Join(dir, "no-main.jar")

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	mf, err := zw.Create("META-INF/MANIFEST.MF")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mf.Write([]byte("Manifest-Version: 1.0\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jarPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := readJarMainClass(jarPath)
	if err != nil {
		t.Fatalf("readJarMainClass: %v", err)
	}
	if got != "" {
		t.Errorf("got %q, want empty string when Main-Class absent", got)
	}
}

func TestFindExportedJarSingle(t *testing.T) {
	dir := t.TempDir()
	jarPath := filepath.Join(dir, "hello.jar")
	if err := os.WriteFile(jarPath, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	// lib/ dir should be ignored (only top-level JARs are the app)
	libDir := filepath.Join(dir, "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, "dep.jar"), []byte("dep"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := findExportedJar(dir)
	if err != nil {
		t.Fatalf("findExportedJar: %v", err)
	}
	if filepath.Base(got) != "hello.jar" {
		t.Errorf("got %q, want hello.jar", got)
	}
}

func TestFindExportedJarNone(t *testing.T) {
	dir := t.TempDir()
	if _, err := findExportedJar(dir); err == nil {
		t.Error("expected error for empty dir, got nil")
	}
}

func TestFindExportedJarMultiple(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.jar", "b.jar"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := findExportedJar(dir); err == nil {
		t.Error("expected error for multiple JARs, got nil")
	}
}

func TestPackDirAsClasspathTar(t *testing.T) {
	dir := t.TempDir()
	// Write two fake dependency JARs.
	deps := map[string][]byte{
		"commons-lang.jar": []byte("lang-content"),
		"guava.jar":        []byte("guava-content"),
	}
	for name, content := range deps {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A non-JAR file should be excluded.
	if err := os.WriteFile(filepath.Join(dir, "readme.txt"), []byte("ignored"), 0o644); err != nil {
		t.Fatal(err)
	}

	outPath := filepath.Join(dir, "out.tar.gz")
	if err := packDirAsClasspathTar(dir, outPath); err != nil {
		t.Fatalf("packDirAsClasspathTar: %v", err)
	}

	// Read back and verify the archive contents.
	f, err := os.Open(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// The archive is gzip+tar; decompress and read entries.
	found := map[string][]byte{}
	rawBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	gr, err := gzip.NewReader(bytes.NewReader(rawBytes))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		var content bytes.Buffer
		if _, err := content.ReadFrom(tr); err != nil {
			t.Fatal(err)
		}
		found[hdr.Name] = content.Bytes()
		// Timestamps must be zero (Unix epoch) for reproducibility.
		if hdr.ModTime.Unix() != 0 {
			t.Errorf("entry %s has non-epoch mtime %v (want Unix epoch 0 for reproducibility)", hdr.Name, hdr.ModTime)
		}
	}
	gr.Close()

	for name, want := range deps {
		got, ok := found[name]
		if !ok {
			t.Errorf("entry %q not found in archive", name)
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("entry %q content mismatch", name)
		}
	}
	if _, ok := found["readme.txt"]; ok {
		t.Error("readme.txt should not be included in classpath tar")
	}
}
