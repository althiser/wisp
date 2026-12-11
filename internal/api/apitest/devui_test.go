package apitest

import (
	"net/http"
	"os"

	"nextserver/internal/webui"
)

func devUI(dir string) http.Handler { return webui.New(os.DirFS(dir)) }
