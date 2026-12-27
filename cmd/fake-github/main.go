// Command fake-github serves the tests' GitHub, for the demo.
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/savid/git-broker/internal/testutil/fakegithub"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:9300", "address to serve on")
	dir := flag.String("dir", "", "empty directory for the repos")
	token := flag.String("token-file", "", "file with the one token it accepts")
	flag.Parse()

	secret, err := os.ReadFile(*token)
	if err != nil {
		log.Fatal(err)
	}

	fake, err := fakegithub.New(*dir, map[string]string{"savid": strings.TrimSpace(string(secret))})
	if err != nil {
		log.Fatal(err)
	}

	for _, name := range flag.Args() {
		if err = fake.AddRepo(name, true); err != nil {
			log.Fatal(err)
		}
	}

	srv := &http.Server{Addr: *listen, Handler: fake, ReadHeaderTimeout: 5 * time.Second}

	log.Fatal(srv.ListenAndServe())
}
