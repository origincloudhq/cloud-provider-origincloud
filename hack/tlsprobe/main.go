// Command tlsprobe makes one HTTPS request and reports whether the TLS
// handshake succeeded. hack/smoke-test-image.sh runs it inside the cloud
// controller manager's image, as the image's user and on the image's file
// system, to prove that a Go program there, as the cloud controller manager
// is, can verify a server's certificate: Go reads its trust store from
// /etc/ssl/certs, and has no roots of its own.
//
//	tlsprobe URL
//
// Any HTTP answer is a success: the handshake is what is checked. Exits 1
// with the error otherwise.
package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: tlsprobe URL")
		os.Exit(2)
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get(os.Args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "tlsprobe: %v\n", err)
		os.Exit(1)
	}
	_ = resp.Body.Close()
	if resp.TLS == nil || !resp.TLS.HandshakeComplete {
		fmt.Fprintf(os.Stderr, "tlsprobe: %s answered without TLS\n", os.Args[1])
		os.Exit(1)
	}
	fmt.Printf("tlsprobe: %s answered %s over TLS, verified as %s\n",
		os.Args[1], resp.Status, resp.TLS.PeerCertificates[0].Subject.CommonName)
}
