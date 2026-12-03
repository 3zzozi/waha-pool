package main

import (
	"net/http"

	"github.com/3zzozi/waha-pool/internal/api"
	"github.com/3zzozi/waha-pool/internal/service"
	"github.com/3zzozi/waha-pool/internal/ui"
)

func init() {
	uiHandler = func(srv *api.Server, s *service.Service) http.Handler { return ui.New(srv, s) }
}
