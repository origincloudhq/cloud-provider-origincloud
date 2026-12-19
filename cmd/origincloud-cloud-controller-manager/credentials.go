package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"

	"go.origincloud.eu/sdk/core"
)

// The values of --credentials: where the provider's Origin Cloud access
// tokens come from.
const (
	// credentialsMetadata is the service account of the instance the cloud
	// controller manager runs on.
	credentialsMetadata = "metadata"
	// credentialsTokenFile is a workload service account, for which the
	// token in --federated-token-file is exchanged.
	credentialsTokenFile = "federated-token-file"
)

// credentialsFor returns the credentials --credentials names, and nothing
// else: neither source falls back to the other, or to another one of the
// SDK's. Neither makes a request, or reads the token file, until a token is
// asked for.
//
// ORIGINCLOUD_METADATA_ENDPOINT and ORIGINCLOUD_STS_ENDPOINT move the
// service a source asks, never which source it is.
//
// --federated-token-file with another source is refused. Its default,
// ORIGINCLOUD_OIDC_TOKEN_FILE, is read here and not by the flag, so that the
// variable alone, which the SDK's other users set, refuses nothing.
func credentialsFor(s *settings) (core.Credentials, error) {
	switch s.credentials {
	case credentialsMetadata:
		if s.tokenFile != "" {
			return nil, errors.New("--federated-token-file is read with --credentials=federated-token-file only: set that, or drop the flag")
		}
		credentials := core.InstanceMetadata()
		if endpoint := os.Getenv("ORIGINCLOUD_METADATA_ENDPOINT"); endpoint != "" {
			credentials.Endpoint = endpoint
		}
		return credentials, nil
	case credentialsTokenFile:
		tokenFile := s.tokenFile
		if tokenFile == "" {
			tokenFile = os.Getenv("ORIGINCLOUD_OIDC_TOKEN_FILE")
		}
		if tokenFile == "" {
			return nil, errors.New("--credentials=federated-token-file needs --federated-token-file, or ORIGINCLOUD_OIDC_TOKEN_FILE")
		}
		endpoint := os.Getenv("ORIGINCLOUD_STS_ENDPOINT")
		if endpoint != "" && !secureEndpoint(endpoint) {
			// The value isn't repeated: a URL can carry a password.
			return nil, errors.New("ORIGINCLOUD_STS_ENDPOINT must be an https URL, or http to a loopback address: the token is sent there")
		}
		credentials := core.FederatedFromFile(tokenFile)
		credentials.Endpoint = endpoint
		return credentials, nil
	default:
		return nil, fmt.Errorf("--credentials must be %s or %s, got %q", credentialsMetadata, credentialsTokenFile, s.credentials)
	}
}

// secureEndpoint reports whether a token may be sent to endpoint: over https,
// or over http to the loopback interface, as a local test server answers. It
// is the SDK's rule for its other exchanges; it has none for this one.
func secureEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		ip := net.ParseIP(u.Hostname())
		return u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
	}
	return false
}
