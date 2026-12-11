package detect

import "testing"

func TestDetectRedis(t *testing.T) {
	next := `"scripts":{"build":"next build","start":"next start"}`
	cases := []struct {
		name  string
		files map[string]string
		root  string
		want  string
	}{
		{"none", map[string]string{"package.json": `{` + next + `,"dependencies":{"next":"16"}}`}, "", ""},
		{"ioredis", map[string]string{"package.json": `{` + next + `,"dependencies":{"next":"16","ioredis":"5"}}`}, "", "ioredis"},
		{"bullmq before redis", map[string]string{"package.json": `{` + next + `,"dependencies":{"next":"16","redis":"5","bullmq":"5"}}`}, "", "bullmq"},
		{"dev dependency", map[string]string{"package.json": `{` + next + `,"dependencies":{"next":"16"},"devDependencies":{"connect-redis":"9"}}`}, "", "connect-redis"},
		{"rate limiter", map[string]string{"package.json": `{` + next + `,"dependencies":{"next":"16","rate-limiter-flexible":"5"}}`}, "", "rate-limiter-flexible"},
		{"bull", map[string]string{"package.json": `{"scripts":{"start":"node a.js"},"dependencies":{"bull":"4"}}`}, "", "bull"},
		{"upstash only", map[string]string{"package.json": `{` + next + `,"dependencies":{"next":"16","@upstash/redis":"1","@upstash/ratelimit":"2"}}`}, "", ""},
		{"peer only", map[string]string{"package.json": `{` + next + `,"dependencies":{"next":"16"},"peerDependencies":{"ioredis":"5"}}`}, "", ""},
		{"example env", map[string]string{"package.json": `{` + next + `,"dependencies":{"next":"16"}}`, ".env.example": "REDIS_URL=redis://localhost:6379\n"}, "", "REDIS_URL"},
		{"commented example", map[string]string{"package.json": `{` + next + `,"dependencies":{"next":"16"}}`, ".env.example": "# REDIS_URL=redis://localhost:6379\n"}, "", ""},
		{"workspace dependency", map[string]string{
			"package.json":                 `{"workspaces":["apps/*","packages/*"]}`,
			"apps/web/package.json":        `{"name":"web",` + next + `,"dependencies":{"next":"16","@acme/queue":"*"}}`,
			"packages/queue/package.json":  `{"name":"@acme/queue","dependencies":{"bullmq":"5"}}`,
			"packages/unused/package.json": `{"name":"@acme/unused","dependencies":{"ioredis":"5"}}`,
		}, "apps/web", "bullmq"},
		{"workspace unused package", map[string]string{
			"package.json":                 `{"workspaces":["apps/*","packages/*"]}`,
			"apps/web/package.json":        `{"name":"web",` + next + `,"dependencies":{"next":"16"}}`,
			"packages/unused/package.json": `{"name":"@acme/unused","dependencies":{"ioredis":"5"}}`,
		}, "apps/web", ""},
		{"suggested worker", map[string]string{
			"package.json":             `{"workspaces":["apps/*"]}`,
			"apps/web/package.json":    `{"name":"web",` + next + `,"dependencies":{"next":"16"}}`,
			"apps/worker/package.json": `{"name":"worker","scripts":{"start":"node w.js"},"dependencies":{"bullmq":"5"}}`,
		}, "apps/web", "bullmq"},
		{"example env at the top", map[string]string{
			"package.json":          `{"workspaces":["apps/*"]}`,
			"apps/web/package.json": `{"name":"web",` + next + `,"dependencies":{"next":"16"}}`,
			".env.example":          "REDIS_URL=\n",
		}, "apps/web", "REDIS_URL"},
	}
	for _, c := range cases {
		dir := write(t, t.TempDir(), c.files)
		r, err := Detect(dir, c.root, Overrides{})
		if err != nil {
			t.Fatal(err)
		}
		if r.Redis != c.want {
			t.Errorf("%s: Redis = %q, want %q", c.name, r.Redis, c.want)
		}
	}
}
