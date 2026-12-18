package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
)

var verbLog bool

func main() {
	mountPoint := flag.String(
		"mount",
		"/mnt/tsdisk",
		"FUSE mount point",
	)

	imagePath := flag.String(
		"image",
		"/srv/guoxin.img",
		"sparse backing image",
	)

	listenAddr := flag.String(
		"listen",
		":6969",
		"HTTP TS stream listener",
	)

	debug := flag.Bool(
		"debug",
		false,
		"FUSE debug",
	)

	noGadget := flag.Bool(
		"no-gadget",
		false,
		"skip USB gadget setup",
	)

	flag.BoolVar(
		&verbLog,
		"verbose",
		false,
		"verbose logging",
	)

	flag.Parse()

	imgFile, err := os.OpenFile(
		*imagePath,
		os.O_RDWR,
		0o666,
	)
	if err != nil {
		log.Fatalf(
			"open sparse image %s: %v",
			*imagePath,
			err,
		)
	}

	defer imgFile.Close()

	st, err := imgFile.Stat()
	if err != nil {
		log.Fatalf(
			"stat sparse image: %v",
			err,
		)
	}

	if !st.Mode().IsRegular() {
		log.Fatalf(
			"%s is not a regular file",
			*imagePath,
		)
	}

	size := uint64(st.Size())

	part, err := findMBRPartition(
		imgFile,
	)
	if err != nil {
		log.Fatalf(
			"find NTFS partition: %v",
			err,
		)
	}

	if verbLog {
		log.Printf(
			"NTFS partition offset=%d size=%d",
			part.Offset,
			part.Size,
		)
	}

	shm, err := NewSHMDisk(
		imgFile,
		size,
	)
	if err != nil {
		log.Fatalf(
			"initialize SHM: %v",
			err,
		)
	}

	/*
		NTFS reads through SHM, so acknowledged writes are visible
		to the NTFS parser before physical persistence.
	*/
	ntfs, err := NewNTFS(
		part,
		shm,
	)
	if err != nil {
		_ = shm.Close()

		log.Fatalf(
			"initialize NTFS tracker: %v",
			err,
		)
	}

	hub := NewHub()

	writer := NewWriter(
		imgFile,
		shm,
	)

	sniffer := NewSniffer(
		hub,
	)

	pipeline := NewWritePipeline(
		writer,
		sniffer,
	)

	reconciler := NewReconciler(
		pipeline.Observed(),
		ntfs,
		shm,
	)

	if err := os.MkdirAll(
		*mountPoint,
		0o755,
	); err != nil {
		_ = shm.Close()

		log.Fatalf(
			"mkdir %s: %v",
			*mountPoint,
			err,
		)
	}

	server, _, err := mountDiskFS(
		*mountPoint,
		imgFile,
		shm,
		writer,
		pipeline,
		ntfs,
		*debug,
	)
	if err != nil {
		_ = shm.Close()

		log.Fatalf(
			"mount FUSE: %v",
			err,
		)
	}

	diskPath := filepath.Join(
		*mountPoint,
		"disk.img",
	)

	log.Printf(
		"FUSE disk: %s",
		diskPath,
	)

	/*
		Start workers only after FUSE mounted successfully.
	*/
	writer.Start()
	sniffer.Start()
	reconciler.Start()
	pipeline.Start()

	httpServer,
		httpListener,
		err := newStreamServer(
		*listenAddr,
		hub,
	)
	if err != nil {
		if unmountErr := server.Unmount(); unmountErr != nil {
			log.Printf(
				"FUSE unmount: %v",
				unmountErr,
			)
		}

		pipeline.CloseWrites()
		pipeline.Wait()
		sniffer.Wait()
		reconciler.Wait()
		writer.Wait()

		_ = shm.Close()

		log.Fatalf(
			"start HTTP server: %v",
			err,
		)
	}

	go serveStreamServer(
		httpServer,
		httpListener,
	)

	log.Printf(
		"Stream: http://localhost%s/stream",
		*listenAddr,
	)

	var gadget *USBGadget

	if !*noGadget {
		gadget = NewUSBGadget(
			diskPath,
		)

		if err := gadget.Setup(); err != nil {
			shutdown(
				server,
				gadget,
				pipeline,
				sniffer,
				reconciler,
				writer,
				httpServer,
				hub,
				shm,
			)

			log.Fatalf(
				"USB gadget setup: %v",
				err,
			)
		}

		log.Printf(
			"USB gadget active, backing %s",
			diskPath,
		)
	} else {
		log.Printf(
			"USB gadget skipped",
		)
	}

	signalCh := make(chan os.Signal, 1)

	signal.Notify(
		signalCh,
		os.Interrupt,
		syscall.SIGTERM,
	)

	<-signalCh

	log.Println(
		"Shutting down...",
	)

	shutdown(
		server,
		gadget,
		pipeline,
		sniffer,
		reconciler,
		writer,
		httpServer,
		hub,
		shm,
	)
}

func shutdown(
	server *fuse.Server,
	gadget *USBGadget,
	pipeline *WritePipeline,
	sniffer *Sniffer,
	reconciler *Reconciler,
	writer *Writer,
	httpServer *http.Server,
	hub *Hub,
	shm *SHMDisk,
) {
	/*
		1. Stop the USB consumer.
	*/
	if gadget != nil {
		gadget.Teardown()
	}

	/*
		2. Stop accepting new FUSE requests.
	*/
	if err := server.Unmount(); err != nil {
		log.Printf(
			"FUSE unmount: %v",
			err,
		)
	}

	/*
		3. Close the FUSE write input.

		This also waits for any fallback SubmitWrite() goroutines
		to finish entering the pipeline.
	*/
	pipeline.CloseWrites()

	/*
		4. Drain the entire pipeline.

		This causes:
		    writes
		        -> sniffer
		        -> observed
		        -> writer

		to finish, and then closes writer input.
	*/
	pipeline.Wait()

	/*
		5. The sniffer has necessarily finished by now.
	*/
	sniffer.Wait()

	/*
		6. All observed writes have now been delivered, so the
		reconciler can finish its final NTFS/SHM reconciliation.
	*/
	reconciler.Wait()

	/*
		7. Drain the physical writer.
	*/
	writer.Wait()

	/*
		8. Final backing-file flush.
	*/
	if err := osSyncBacking(writer); err != nil {
		log.Printf("backing image finalization: %v", err)
	}

	/*
		9. Stop HTTP after no more TS will be generated.
	*/
	ctx,
		cancel := context.WithTimeout(
		context.Background(),
		2*time.Second,
	)

	_ = httpServer.Shutdown(ctx)

	cancel()

	hub.Close()

	/*
		10. Only now is it safe to destroy the SHM overlay.
	*/
	if err := shm.Close(); err != nil {
		log.Printf(
			"SHM close: %v",
			err,
		)
	}
}

func osSyncBacking(
	writer *Writer,
) error {
	if writer == nil ||
		writer.disk == nil {
		return nil
	}

	if err := writer.disk.Sync(); err != nil {
		return err
	}
	return writer.Err()
}
