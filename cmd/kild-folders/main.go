// Command kild-folders fills and packs the cache folders of a build (D470). The
// builder runs it in a BuildKit step of its own, as only a step reaches a cache
// mount: the job and the archives are in the first folder, and what it makes goes to
// the second.
package main

import (
	"fmt"
	"os"

	"github.com/lu2000luk/kild/core/toolcache/folders"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: kild-folders <in> <out>. Kild runs this by itself")
		os.Exit(2)
	}
	job, err := folders.ReadJob(os.Args[1])
	if err == nil {
		err = job.Run(os.Args[1], os.Args[2], true)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "kild-folders:", err)
		os.Exit(1)
	}
}
