// LoadBalancer is a Fastly Compute service that balances traffic across two
// groups of backends. Both groups reach the same servers over different ISPs:
// group A is the primary path and group B is the failover path. Each group is
// weighted round robin internally, and the choice between the groups is a
// failover, not a balance — group B only sees traffic when group A cannot
// serve the request.
//
// Everything operational (backend membership, weights, and the site-wide
// maintenance flag) lives in a Fastly Config Store, so it can be changed
// without deploying a new package. See internal/lb/config.go for the keys.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/fastly/compute-sdk-go/configstore"
	"github.com/fastly/compute-sdk-go/fsthttp"

	"loadbalancer/internal/lb"
)

func main() {
	fmt.Println("FASTLY_SERVICE_VERSION:", os.Getenv("FASTLY_SERVICE_VERSION"))

	fsthttp.ServeFunc(func(ctx context.Context, w fsthttp.ResponseWriter, r *fsthttp.Request) {
		store, err := configstore.Open(lb.StoreName)
		if err != nil {
			// Without configuration we have no idea where to send traffic,
			// so fail closed rather than guessing.
			fmt.Printf("lb: opening config store %q: %v\n", lb.StoreName, err)
			serveUnavailable(w, "Load balancer configuration is unavailable.")
			return
		}

		cfg, err := lb.Load(store)
		if err != nil {
			fmt.Printf("lb: loading configuration: %v\n", err)
			serveUnavailable(w, "Load balancer configuration is invalid.")
			return
		}

		lb.NewRouter(cfg).Serve(ctx, w, r)
	})
}

func serveUnavailable(w fsthttp.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(fsthttp.StatusServiceUnavailable)
	fmt.Fprintln(w, msg)
}
