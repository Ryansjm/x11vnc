// novnc-server: a VNC server for systems x11vnc does not run on, made to go
// with the noVNC fork (monitors, video, files and the rest of its extras).
package main

import (
	"flag"
	"log"
	"net"
	"os"
	"strings"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:5900", "address to listen on")
	backend := flag.String("backend", "auto", "auto, or fake (a test picture)")
	pwFile := flag.String("password-file", "", "file with the password (first line); NOVNC_SERVER_PASSWORD also works")
	fps := flag.Int("fps", 30, "most updates per second")
	noPw := flag.Bool("allow-no-password", false, "allow no password on an address other than this computer")
	raw := flag.Bool("raw", false, "send only raw pixels (for finding problems; uses a lot of bandwidth)")
	name := flag.String("name", "", "desktop name (default: the computer's name)")
	flag.Parse()

	password := os.Getenv("NOVNC_SERVER_PASSWORD")
	if *pwFile != "" {
		b, err := os.ReadFile(*pwFile)
		if err != nil {
			log.Fatal(err)
		}
		password = strings.SplitN(strings.TrimRight(string(b), "\r\n"), "\n", 2)[0]
		password = strings.TrimRight(password, "\r")
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		log.Fatal(err)
	}
	if ip := net.ParseIP(host); password == "" && !*noPw && (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
		log.Fatal("refusing to listen on " + *listen + " without a password (set one, or use -allow-no-password)")
	}
	if *fps < 1 || *fps > 60 {
		*fps = 30
	}

	var be Backend
	if *backend == "fake" {
		be = newFakeBackend()
	} else {
		be, err = newBackend(*backend)
		if err != nil {
			log.Fatal(err)
		}
	}
	defer be.Close()
	if *name == "" {
		*name, _ = os.Hostname()
	}
	s := &server{be: be, cap: &capturer{be: be}, password: password, name: *name, fps: *fps, raw: *raw}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("listening on %s (%s)", l.Addr(), map[bool]string{true: "with a password", false: "no password"}[password != ""])
	for {
		conn, err := l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go s.serve(conn)
	}
}
