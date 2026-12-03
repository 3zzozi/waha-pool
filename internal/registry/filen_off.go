//go:build !filen

package registry

import (
	"context"
	"errors"

	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/filen"
)

func buildFilen(Env, config.Provider) (providers.Provider, error) {
	return nil, errors.New(filen.BuildHint)
}

func filenLogin(context.Context, map[string]string) ([]byte, error) {
	return nil, errors.New(filen.BuildHint)
}
