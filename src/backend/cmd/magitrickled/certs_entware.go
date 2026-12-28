//go:build entware

package main

import (
	"os"

	"magitrickle/constant"
)

// Go looks for root certificates only under /etc, while Entware installs its
// ca-bundle under /opt. Certificates in the firmware's /etc/ssl/certs are still
// loaded as well. An explicit SSL_CERT_FILE wins.
func init() {
	useEntwareCertificates(constant.CertFile)
}

func useEntwareCertificates(path string) {
	if os.Getenv("SSL_CERT_FILE") != "" {
		return
	}
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		_ = os.Setenv("SSL_CERT_FILE", path)
	}
}
