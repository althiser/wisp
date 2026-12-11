package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nextserver/internal/detect"
	"nextserver/internal/dotenv"
)

func TestStoragePathFor(t *testing.T) {
	const st = `C:\ns\sites\app\storage`
	for _, c := range []struct{ name, example, want string }{
		{"APP_SECRETS_FILE", "/secrets/app-secrets.json", st + `\secrets\app-secrets.json`},
		{"ASSET_DIR", "/data/assets", st + `\assets`},
		{"CLIP_TMP_DIR", "/data/clips-tmp", st + `\clips-tmp`},
		{"ASSET_DIR", "./.assets", st + `\assets`},
		{"ASSET_DIR", `"/data/assets/"`, st + `\assets`},
		{"DB_PATH", "/data/app.db", st + `\app.db`},
		{"CONFIG_FILE", "/app/config/settings.json", st + `\config\settings.json`},
		{"UPLOAD_DIR", "/var/lib/app/uploads", st + `\uploads`},
		{"CACHE_DIR", "/data/cache.d", st + `\cache.d`},
		{"SQLITE_FILE", `D:\stuff\local.db`, st + `\stuff\local.db`},
		{"ASSET_DIR", "", st + `\asset`},
		{"UPLOADS_FOLDER", "uploads", st + `\uploads`},
		{"APP_SECRETS_FILE", "", st + `\app_secrets`},
		{"MEDIA_DIRECTORY", "https://cdn.example.com/media", st + `\media`},
		{"OUT", "/", st + `\out`},
	} {
		if got := StoragePathFor(st, c.name, c.example); got != c.want {
			t.Errorf("StoragePathFor(%s, %q) = %q, want %q", c.name, c.example, got, c.want)
		}
	}
}

func TestIsPathSetting(t *testing.T) {
	for _, c := range []struct {
		name, example string
		want          bool
	}{
		{"ASSET_DIR", "", true},
		{"UPLOAD_DIRECTORY", "", true},
		{"KEY_PATH", "", true},
		{"APP_SECRETS_FILE", "", true},
		{"MEDIA_FOLDER", "", true},
		{"STORE", "/data/store", true},
		{"STORE", "./.store", true},
		{"STORE", "../shared", true},
		{"STORE", `C:\data`, true},
		{"DATABASE_URL", "postgres://u@db/x", false},
		{"CALLBACK_PATH", "https://example.com/cb", false},
		{"SECRET", "changeme", false},
		{"DIR", "", false},
		{"API_URL", "//cdn.example.com", false},
		{"NEXT_PUBLIC_BASE_PATH", "/blog", false},
	} {
		if got := IsPathSetting(c.name, c.example); got != c.want {
			t.Errorf("IsPathSetting(%s, %q) = %v", c.name, c.example, got)
		}
	}
}

func TestStorageFolders(t *testing.T) {
	st := filepath.Join(t.TempDir(), "storage")
	if err := os.Mkdir(st, 0o755); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"APP_SECRETS_FILE": st + `\secrets\app-secrets.json`,
		"ASSET_DIR":        st + `\assets`,
		"CACHE_DIR":        st + `\cache.d`,
		"DB":               st + `\db\app.sqlite`,
		"ROOT":             st,
		"ESCAPE_DIR":       st + `\..\outside`,
		"OTHER_DIR":        `C:\elsewhere\x`,
		"RELATIVE_DIR":     `storage\x`,
		"API_URL":          "https://example.com",
		"QUOTED_DIR":       `"` + st + `\quoted"`,
	}
	got := StorageFolders(st, vars)
	want := []string{st + `\assets`, st + `\cache.d`, st + `\db`, st + `\quoted`, st + `\secrets`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("folders %v\nwant %v", got, want)
	}
	if err := EnsureStorageFolders(st, vars); err != nil {
		t.Fatal(err)
	}
	for _, d := range want {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			t.Fatalf("%s not made: %v", d, err)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(st), "outside")); !os.IsNotExist(err) {
		t.Fatalf("made a folder outside the storage folder: %v", err)
	}
	if _, err := os.Stat(st + `\secrets\app-secrets.json`); !os.IsNotExist(err) {
		t.Fatal("made the file's own name a folder")
	}
}

// A link inside the storage folder (the site's account can make one) is
// never followed: nothing is created through it.
func TestEnsureStorageFoldersRefusesLinks(t *testing.T) {
	base := t.TempDir()
	st, outside := filepath.Join(base, "storage"), filepath.Join(base, "outside")
	os.Mkdir(st, 0o755)
	os.Mkdir(outside, 0o755)
	if out, err := exec.Command("cmd", "/d", "/c", "mklink", "/J", filepath.Join(st, "link"), outside).CombinedOutput(); err != nil {
		t.Skipf("mklink /J: %v %s", err, out)
	}
	err := EnsureStorageFolders(st, map[string]string{"ASSET_DIR": st + `\link\assets`})
	if err == nil || !strings.Contains(err.Error(), "link") {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "assets")); !os.IsNotExist(err) {
		t.Fatal("created a folder through a junction")
	}
	// The storage folder itself replaced by a junction.
	os.Remove(filepath.Join(st, "link"))
	os.Remove(st)
	if out, err := exec.Command("cmd", "/d", "/c", "mklink", "/J", st, outside).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v %s", err, out)
	}
	if err := EnsureStorageFolders(st, map[string]string{"ASSET_DIR": st + `\assets`}); err == nil {
		t.Fatal("followed a junction storage folder")
	}
	if _, err := os.Stat(filepath.Join(outside, "assets")); !os.IsNotExist(err) {
		t.Fatal("created a folder through the storage junction")
	}
}

func TestFindMissingPath(t *testing.T) {
	const st = `C:\ns\sites\app\storage`
	for _, c := range []struct {
		name     string
		out      string
		vars     map[string]string
		examples map[string]string
		want     *MissingPath
	}{
		{"node ENOENT, setting", "Error: ENOENT: no such file or directory, mkdir '/data/assets'\n    at Object.mkdirSync (node:fs:1372:26)",
			map[string]string{"ASSET_DIR": "/data/assets", "API_URL": "https://x"}, nil,
			&MissingPath{Path: "/data/assets", Folder: true, Setting: "ASSET_DIR", Set: true, Value: st + `\assets`}},
		{"node EPERM on the resolved drive path above the setting", "Error: EPERM: operation not permitted, mkdir 'C:\\data'",
			map[string]string{"ASSET_DIR": "/data/assets"}, nil,
			&MissingPath{Path: "/data/assets", Folder: true, Setting: "ASSET_DIR", Set: true, Value: st + `\assets`}},
		{"node object, example value", "{\n  errno: -4058,\n  code: 'ENOENT',\n  syscall: 'open',\n  path: '/secrets/app-secrets.json'\n}",
			nil, map[string]string{"APP_SECRETS_FILE": "/secrets/app-secrets.json"},
			&MissingPath{Path: "/secrets/app-secrets.json", Setting: "APP_SECRETS_FILE", Value: st + `\secrets\app-secrets.json`}},
		{"file below the setting's folder", "Error: ENOENT: no such file or directory, open '/data/clips-tmp/a.mp4'",
			map[string]string{"CLIP_TMP_DIR": "/data/clips-tmp"}, nil,
			&MissingPath{Path: "/data/clips-tmp", Folder: true, Setting: "CLIP_TMP_DIR", Set: true, Value: st + `\clips-tmp`}},
		{"python, no setting", "FileNotFoundError: [Errno 2] No such file or directory: '/var/lib/app/state.json'", nil, nil,
			&MissingPath{Path: "/var/lib/app/state.json"}},
		{"go on windows", "open /data/x.db: The system cannot find the path specified.", nil, nil,
			&MissingPath{Path: "/data/x.db"}},
		{"shell", "cat: /srv/config: No such file or directory", nil, nil,
			&MissingPath{Path: "/srv/config", Folder: true}},
		{"setting outside the usual roots", "Error: EACCES: permission denied, open '/config/app.json'",
			map[string]string{"CONFIG_FILE": "/config/app.json"}, nil,
			&MissingPath{Path: "/config/app.json", Setting: "CONFIG_FILE", Set: true, Value: st + `\config\app.json`}},
		{"not a Linux root, no setting", "Error: ENOENT: no such file or directory, open '/config/app.json'", nil, nil, nil},
		{"windows path, no setting", "Error: ENOENT: no such file or directory, open 'C:\\data\\x.json'", nil, nil, nil},
		{"release folder path", "Error: ENOENT: no such file or directory, open 'C:\\ns\\sites\\app\\releases\\abc\\x.json'", nil, nil, nil},
		{"module not found", "Error: Cannot find module '/app/server.js'", nil, nil, nil},
		{"nothing", "ready on port 3000", nil, nil, nil},
	} {
		got := FindMissingPath(PathInput{Output: strings.Split(c.out, "\n"), Vars: c.vars, Examples: c.examples, Storage: st})
		if got != nil {
			if got.Message == "" {
				t.Errorf("%s: no message", c.name)
			}
			got.Message = ""
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestMissingPathMessage(t *testing.T) {
	mp := FindMissingPath(PathInput{Output: []string{"Error: ENOENT: no such file or directory, mkdir '/data/assets'"},
		Vars: map[string]string{"ASSET_DIR": "/data/assets"}, Storage: `C:\s`})
	want := "The app tried to use the folder /data/assets, which is a path from a Linux or Docker setup and doesn't exist on this PC. Its ASSET_DIR setting can point at this site's storage folder instead."
	if mp == nil || mp.Message != want {
		t.Fatalf("%+v", mp)
	}
	mp = FindMissingPath(PathInput{Output: []string{"open /secrets/x.json: no such file or directory"}})
	if mp == nil || !strings.HasPrefix(mp.Message, "The app tried to use the file /secrets/x.json,") || !strings.Contains(mp.Message, "If one of its settings holds that path") {
		t.Fatalf("%+v", mp)
	}
}

func TestExampleValues(t *testing.T) {
	x := &detect.EnvExample{Lines: []dotenv.ExampleLine{{Kind: "variable", Name: "ASSET_DIR", Example: "/data/assets"}, {Kind: "variable", Name: "SECRET", Example: ""}},
		Others: []detect.EnvExampleSection{{Lines: []dotenv.ExampleLine{{Kind: "variable", Name: "CLIP_TMP_DIR", Example: "/data/clips-tmp"}}}}}
	got := ExampleValues(x, map[string]string{"asset_dir": "C:\\x"})
	if !reflect.DeepEqual(got, map[string]string{"CLIP_TMP_DIR": "/data/clips-tmp"}) {
		t.Fatalf("%v", got)
	}
	if ExampleValues(nil, nil) != nil {
		t.Fatal("nil example")
	}
}
