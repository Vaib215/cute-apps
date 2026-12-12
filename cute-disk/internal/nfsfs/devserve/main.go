// Command devserve serves an in-memory disk over NFS for manual testing of the
// nfsfs front end: devserve [-port N] [-mount DIR] [-trace].
// With -mount it mounts DIR and unmounts it on Ctrl-C.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	nfs "github.com/willscott/go-nfs"

	"github.com/Vaib215/cute-apps/cute-disk/internal/nfsfs"
	"github.com/Vaib215/cute-apps/cute-disk/internal/nfsfs/memback"
)

func main() {
	port := flag.Int("port", 0, "loopback port (0 = any)")
	mnt := flag.String("mount", "", "mount point to mount and unmount")
	trace := flag.Bool("trace", false, "log every NFS call")
	flag.Parse()
	if *trace {
		nfs.Log.SetLevel(nfs.TraceLevel)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	addr, stop, err := nfsfs.ServePort(ctx, memback.New(), 0xC0FFEE, *port)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("PORT %d\n", addr.Port)
	if *mnt != "" {
		if err := nfsfs.Mount(addr, *mnt); err != nil {
			log.Fatal(err)
		}
		fmt.Println("MOUNTED", *mnt)
	}
	<-ctx.Done()
	if *mnt != "" {
		if err := nfsfs.Unmount(*mnt, true); err != nil {
			log.Print(err)
		}
	}
	if err := stop(); err != nil {
		log.Print(err)
	}
}
