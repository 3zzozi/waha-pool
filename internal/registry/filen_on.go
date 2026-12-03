//go:build filen

package registry

import (
	"context"

	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/filen"
)

func buildFilen(env Env, p config.Provider) (providers.Provider, error) {
	session, err := env.getSecret(p.ID, "session")
	if err != nil {
		return nil, err
	}
	return filen.New(filen.Config{ID: p.ID, Session: []byte(session)})
}

func filenLogin(ctx context.Context, fields map[string]string) ([]byte, error) {
	return filen.Login(ctx, fields["email"], fields["password"], fields["two_factor_code"])
}
