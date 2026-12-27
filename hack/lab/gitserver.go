// The lab's git server: the repositories in a folder over HTTP, for Flux to pull from.
// go run hack/lab/gitserver.go <address> <folder>
package main

import (
	"log"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
)

func main() {
	git, err := exec.LookPath("git")
	if err != nil {
		log.Fatal(err)
	}

	log.Fatal(http.ListenAndServe(os.Args[1], &cgi.Handler{
		Path: git, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + os.Args[2], "GIT_HTTP_EXPORT_ALL=1"},
	}))
}
