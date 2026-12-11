package api

import (
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"nextserver/internal/dotenv"
	"nextserver/internal/paths"
)

var siteNameRE = regexp.MustCompile(`^(?:[a-z]|[a-z][a-z0-9-]{0,38}[a-z0-9])$`)

// validSiteName applies the contract's rule plus the folder rules of
// package paths (no "--", no Windows device names).
func validSiteName(name string) bool {
	return siteNameRE.MatchString(name) && paths.ValidateSiteName(name) == nil
}

func siteNameMessage(name string) string {
	switch {
	case name == "":
		return "Enter a name."
	case len(name) > 40:
		return "Use at most 40 characters."
	case siteNameRE.MatchString(name):
		if strings.Contains(name, "--") {
			return "Don't use two hyphens in a row."
		}
		return "This name is reserved by Windows. Choose another."
	default:
		return "Use lower-case letters, digits and hyphens, starting with a letter and not ending with a hyphen."
	}
}

// normalizeDomain lowercases and checks one hostname. It returns the
// normalised name or a message.
func normalizeDomain(d string) (string, string) {
	d = strings.ToLower(strings.TrimSpace(d))
	d = strings.TrimSuffix(d, ".")
	if d == "" {
		return "", "Enter a domain."
	}
	if d == "localhost" || strings.HasSuffix(d, ".localhost") {
		return "", "Local addresses work already. Enter a public domain such as shop.example.com."
	}
	if len(d) > 253 {
		return "", "This domain is too long."
	}
	if net.ParseIP(d) != nil {
		return "", "Enter a domain name, not an IP address."
	}
	labels := strings.Split(d, ".")
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return "", "This isn't a valid domain."
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", "This isn't a valid domain."
			}
		}
	}
	if _, err := strconv.Atoi(labels[len(labels)-1]); err == nil {
		return "", "This isn't a valid domain."
	}
	return d, ""
}

func validateDomains(in []string, fe *fieldErrors) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for i, d := range in {
		n, msg := normalizeDomain(d)
		path := "domains." + strconv.Itoa(i)
		if msg != "" {
			fe.add(path, msg)
			continue
		}
		if seen[n] {
			fe.add(path, "This domain is listed twice.")
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

// maxEnvValue is the largest variable value (docs/api.md 5.2).
const maxEnvValue = 64 << 10

func validateEnvVars(prefix string, vars map[string]string, fe *fieldErrors) {
	for k, v := range vars {
		path := prefix + "." + k
		switch {
		case !dotenv.ValidKey(k):
			fe.add(path, "Names use letters, digits and _, and don't start with a digit.")
		case len(v) > maxEnvValue:
			fe.add(path, "This value is too long (the limit is 64 KB).")
		case strings.ContainsRune(v, 0):
			fe.add(path, "This value contains a character that isn't allowed.")
		}
	}
}

// ---- sources ---------------------------------------------------------------

var (
	driveRE      = regexp.MustCompile(`^[A-Za-z]:\\`)
	uncRE        = regexp.MustCompile(`^\\\\[^\\/:*?"<>|]+\\[^\\/:*?"<>|]+`)
	localProxyRE = regexp.MustCompile(`^(?:proxy:)?(?:https?://)?(?:(?:localhost|127\.0\.0\.1|\[::1\]):)?\d{2,5}(?:/.*)?$`)
	ghPart       = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// validateSource checks and normalises a source. Fields use prefix
// ("source").
func validateSource(prefix string, in sourceBody, fe *fieldErrors) SourceInput {
	switch in.Kind {
	case KindFolder:
		p := strings.TrimSpace(in.Path)
		if p == "" {
			fe.add(prefix+".path", "Enter the folder's full path, for example C:\\Sites\\blog.")
			return SourceInput{}
		}
		if localProxyRE.MatchString(strings.ToLower(p)) {
			return SourceInput{Kind: KindFolder, Path: p}
		}
		p = strings.ReplaceAll(p, "/", `\`)
		if !(driveRE.MatchString(p) || uncRE.MatchString(p)) || strings.ContainsAny(p[2:], `*?"<>|`) || strings.ContainsRune(p, 0) || len(p) > 1024 {
			fe.add(prefix+".path", "Enter a full folder path, such as C:\\Sites\\blog or \\\\server\\share\\blog.")
			return SourceInput{}
		}
		if len(p) > 3 {
			p = strings.TrimRight(p, `\`)
		}
		return SourceInput{Kind: KindFolder, Path: p}
	case KindGitHub:
		u, branch, msg := normalizeGitHubURL(in.URL)
		if msg != "" {
			fe.add(prefix+".url", msg)
			return SourceInput{}
		}
		var b *string
		if in.Branch != nil && strings.TrimSpace(*in.Branch) != "" {
			v := strings.TrimSpace(*in.Branch)
			if !validBranch(v) {
				fe.add(prefix+".branch", "This isn't a valid branch name.")
				return SourceInput{}
			}
			b = &v
		} else if branch != "" {
			b = &branch
		}
		tp := ""
		if in.TagPattern != nil {
			tp = strings.TrimSpace(*in.TagPattern)
			if tp != "" && !tagPatternRE.MatchString(tp) {
				fe.add(prefix+".tagPattern", "Enter a tag pattern such as v* or release-*.")
				return SourceInput{}
			}
		}
		return SourceInput{Kind: KindGitHub, URL: u, Branch: b, TagPattern: tp}
	case "":
		fe.add(prefix+".kind", "Choose where the code comes from.")
	default:
		fe.add(prefix+".kind", "This kind of source isn't supported.")
	}
	return SourceInput{}
}

// normalizeGitHubURL accepts https://github.com/<owner>/<repo> with an
// optional .git, /tree/<branch> or trailing slash.
func normalizeGitHubURL(raw string) (normalized, branch, msg string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", "Enter the repo's address, for example https://github.com/acme/blog."
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", "Enter the repo's address, for example https://github.com/acme/blog."
	}
	host := strings.ToLower(u.Hostname())
	if host == "www.github.com" {
		host = "github.com"
	}
	if host != "github.com" {
		return "", "", "Only GitHub repos are supported for now."
	}
	if u.Scheme != "https" && u.Scheme != "http" || u.User != nil || u.Port() != "" {
		return "", "", "Enter the repo's address, for example https://github.com/acme/blog."
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return "", "", "Enter the full repo address, including the owner, for example https://github.com/acme/blog."
	}
	owner, repo := parts[0], strings.TrimSuffix(parts[1], ".git")
	if !ghPart.MatchString(owner) || !ghPart.MatchString(repo) || repo == "." || repo == ".." {
		return "", "", "This isn't a valid GitHub repo address."
	}
	rest := parts[2:]
	switch {
	case len(rest) == 0:
	case rest[0] == "tree" && len(rest) >= 2:
		branch = strings.Join(rest[1:], "/")
		if !validBranch(branch) {
			return "", "", "This isn't a valid GitHub repo address."
		}
	default:
		return "", "", "Enter the repo's main address, for example https://github.com/acme/blog."
	}
	return "https://github.com/" + owner + "/" + repo, branch, ""
}

// validBranch is a conservative subset of git's ref-name rules.
func validBranch(b string) bool {
	if b == "" || len(b) > 255 || strings.HasPrefix(b, "-") || strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") ||
		strings.HasSuffix(b, ".lock") || strings.HasSuffix(b, ".") || strings.Contains(b, "..") || strings.Contains(b, "//") || strings.Contains(b, "@{") {
		return false
	}
	for _, r := range b {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return false
		}
	}
	return true
}

// cleanRelDir validates a relative folder (rootDir, outputDir): forward
// slashes, no "..", no absolute path. It returns the cleaned value or a
// message.
func cleanRelDir(v string) (string, string) {
	v = strings.TrimSpace(strings.ReplaceAll(v, `\`, "/"))
	v = strings.Trim(v, "/")
	for strings.HasPrefix(v, "./") {
		v = strings.TrimPrefix(v, "./")
	}
	if v == "" || v == "." {
		return "", ""
	}
	if strings.Contains(v, ":") || len(v) > 260 || strings.ContainsAny(v, `*?"<>|`) || strings.ContainsRune(v, 0) {
		return "", "Enter a folder inside the project, such as apps/web."
	}
	for _, seg := range strings.Split(v, "/") {
		if seg == ".." || seg == "" {
			return "", "Enter a folder inside the project, such as apps/web."
		}
	}
	return v, ""
}

var nodeVersionRE = regexp.MustCompile(`^v?\d{1,3}(\.\d{1,4}){0,2}$`)

// configFieldBody is one config field as decoded: absent, null, or a string.
type configFieldBody = Optional[string]

type configBody struct {
	RootDir        configFieldBody `json:"rootDir"`
	InstallCommand configFieldBody `json:"installCommand"`
	BuildCommand   configFieldBody `json:"buildCommand"`
	StartCommand   configFieldBody `json:"startCommand"`
	ReleaseCommand configFieldBody `json:"releaseCommand"`
	ReleaseFolder  configFieldBody `json:"releaseFolder"`
	CheckCommands  Optional[bool]  `json:"checkCommands"`
	OutputDir      configFieldBody `json:"outputDir"`
	NodeVersion    configFieldBody `json:"nodeVersion"`
	HealthPath     configFieldBody `json:"healthPath"`

	BackgroundProcesses Optional[[]backgroundBody] `json:"backgroundProcesses"`
	AutoDeploy          Optional[bool]             `json:"autoDeploy"`
	CopyAllFiles        Optional[bool]             `json:"copyAllFiles"`
	LegacyOpenSSL       Optional[bool]             `json:"legacyOpenSSL"`
	Standalone          Optional[bool]             `json:"standalone"`
	LiveFolder          Optional[bool]             `json:"liveFolder"`
}

// backgroundBody is one background process as decoded.
type backgroundBody struct {
	Name    *string `json:"name"`
	Folder  *string `json:"folder"`
	Command *string `json:"command"`
}

// maxBackground is the most background processes a site may have.
const maxBackground = 8

const maxCommand = 2000

// validateConfig turns a decoded config into a ConfigPatch. Paths use the
// prefix "config".
func validateConfig(in configBody, fe *fieldErrors) ConfigPatch {
	var out ConfigPatch
	conv := func(o configFieldBody) ConfigValue {
		if !o.Set {
			return ConfigValue{}
		}
		if o.Null {
			return ConfigValue{Set: true}
		}
		v := strings.TrimSpace(o.Value)
		if v == "" {
			return ConfigValue{Set: true}
		}
		return ConfigValue{Set: true, Value: &v}
	}
	command := func(name string, o configFieldBody, required bool) ConfigValue {
		cv := conv(o)
		if !cv.Set {
			return cv
		}
		path := "config." + name
		if cv.Value == nil {
			if required {
				fe.add(path, "This can't be empty.")
			}
			return cv
		}
		v := *cv.Value
		if len(v) > maxCommand || strings.ContainsAny(v, "\r\n\x00") || !utf8.ValidString(v) {
			fe.add(path, "Enter a single-line command.")
		}
		return cv
	}
	reldir := func(name string, o configFieldBody) ConfigValue {
		cv := conv(o)
		if cv.Value == nil {
			return cv
		}
		v, msg := cleanRelDir(*cv.Value)
		if msg != "" {
			fe.add("config."+name, msg)
			return cv
		}
		if v == "" {
			return ConfigValue{Set: true}
		}
		return ConfigValue{Set: true, Value: &v}
	}

	out.RootDir = reldir("rootDir", in.RootDir)
	if in.OutputDir.Set && !in.OutputDir.Null && strings.TrimSpace(in.OutputDir.Value) == "." {
		dot := "."
		out.OutputDir = ConfigValue{Set: true, Value: &dot}
	} else {
		out.OutputDir = reldir("outputDir", in.OutputDir)
	}
	out.InstallCommand = command("installCommand", in.InstallCommand, false)
	out.BuildCommand = command("buildCommand", in.BuildCommand, false)
	out.StartCommand = command("startCommand", in.StartCommand, false)
	out.ReleaseCommand = command("releaseCommand", in.ReleaseCommand, false)
	out.ReleaseFolder = releaseFolderValue(in.ReleaseFolder, fe)
	if in.CheckCommands.Set && !in.CheckCommands.Null {
		v := in.CheckCommands.Value
		out.CheckCommands = &v
	}

	out.NodeVersion = conv(in.NodeVersion)
	if out.NodeVersion.Set {
		if out.NodeVersion.Value == nil {
			fe.add("config.nodeVersion", "Choose a Node version.")
		} else if v := *out.NodeVersion.Value; !nodeVersionRE.MatchString(v) {
			fe.add("config.nodeVersion", "Enter a Node version such as 22 or 22.12.0.")
		} else {
			v = strings.TrimPrefix(v, "v")
			out.NodeVersion.Value = &v
		}
	}

	if in.AutoDeploy.Set {
		if in.AutoDeploy.Null {
			fe.add("config.autoDeploy", "Choose on or off.")
		} else {
			v := in.AutoDeploy.Value
			out.AutoDeploy = &v
		}
	}
	if in.CopyAllFiles.Set {
		if in.CopyAllFiles.Null {
			fe.add("config.copyAllFiles", "Choose on or off.")
		} else {
			v := in.CopyAllFiles.Value
			out.CopyAllFiles = &v
		}
	}
	if in.LegacyOpenSSL.Set {
		if in.LegacyOpenSSL.Null {
			fe.add("config.legacyOpenSSL", "Choose on or off.")
		} else {
			v := in.LegacyOpenSSL.Value
			out.LegacyOpenSSL = &v
		}
	}
	if in.Standalone.Set {
		if in.Standalone.Null {
			fe.add("config.standalone", "Choose on or off.")
		} else {
			v := in.Standalone.Value
			out.Standalone = &v
		}
	}
	if in.LiveFolder.Set {
		if in.LiveFolder.Null {
			fe.add("config.liveFolder", "Choose on or off.")
		} else {
			v := in.LiveFolder.Value
			out.LiveFolder = &v
		}
	}

	out.HealthPath = conv(in.HealthPath)
	if out.HealthPath.Set {
		if out.HealthPath.Value == nil {
			root := "/"
			out.HealthPath.Value = &root
		} else if v := *out.HealthPath.Value; !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || len(v) > 2000 || strings.ContainsAny(v, " \r\n\t\x00#") {
			fe.add("config.healthPath", "Enter a path on the site, starting with /.")
		}
	}

	if bp := in.BackgroundProcesses; bp.Set {
		list := []BackgroundProcessInput{}
		if !bp.Null {
			if len(bp.Value) > maxBackground {
				fe.add("config.backgroundProcesses", "A site can have at most 8 background processes.")
			}
			for i, b := range bp.Value {
				path := "config.backgroundProcesses." + strconv.Itoa(i) + "."
				var item BackgroundProcessInput
				if b.Name != nil {
					item.Name = strings.TrimSpace(*b.Name)
					if item.Name != "" && !processNameRE.MatchString(item.Name) {
						fe.add(path+"name", "Use up to 31 lower-case letters, digits and hyphens, starting with a letter.")
					}
				}
				if b.Folder != nil {
					v, msg := cleanRelDir(*b.Folder)
					if msg != "" {
						fe.add(path+"folder", msg)
					}
					item.Folder = v
				}
				if b.Command != nil {
					item.Command = strings.TrimSpace(*b.Command)
					if len(item.Command) > maxCommand || strings.ContainsAny(item.Command, "\r\n\x00") || !utf8.ValidString(item.Command) {
						fe.add(path+"command", "Enter a single-line command.")
					}
				}
				list = append(list, item)
			}
		}
		out.BackgroundProcesses = &list
	}
	return out
}

// tagPatternRE is a tag pattern's shape (the backend checks the glob).
var tagPatternRE = regexp.MustCompile(`^[A-Za-z0-9._*?\[\]/!+@{},-]{1,100}$`)

// releaseFolderValue validates config.releaseFolder: null or "" =
// automatic (Set, Value nil), "." the top folder, else a folder inside the
// source.
func releaseFolderValue(o configFieldBody, fe *fieldErrors) ConfigValue {
	if !o.Set {
		return ConfigValue{}
	}
	if o.Null {
		return ConfigValue{Set: true}
	}
	v := strings.TrimSpace(o.Value)
	if v == "" {
		return ConfigValue{Set: true}
	}
	if v == "." || v == "./" {
		top := "."
		return ConfigValue{Set: true, Value: &top}
	}
	c, msg := cleanRelDir(v)
	if msg != "" {
		fe.add("config.releaseFolder", msg)
		return ConfigValue{}
	}
	if c == "" {
		c = "."
	}
	return ConfigValue{Set: true, Value: &c}
}
