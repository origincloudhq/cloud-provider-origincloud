package main

import (
	"errors"
	"fmt"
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
func credentialsFor(s *settings) (core.Credentials, error) {
	switch s.credentials {
	case credentialsMetadata:
		credentials := core.InstanceMetadata()
		if endpoint := os.Getenv("ORIGINCLOUD_METADATA_ENDPOINT"); endpoint != "" {
			credentials.Endpoint = endpoint
		}
		return credentials, nil
	case credentialsTokenFile:
		if s.tokenFile == "" {
			return nil, errors.New("--credentials=federated-token-file needs --federated-token-file, or ORIGINCLOUD_OIDC_TOKEN_FILE")
		}
		credentials := core.FederatedFromFile(s.tokenFile)
		credentials.Endpoint = os.Getenv("ORIGINCLOUD_STS_ENDPOINT")
		return credentials, nil
	default:
		return nil, fmt.Errorf("--credentials must be %s or %s, got %q", credentialsMetadata, credentialsTokenFile, s.credentials)
	}
}
