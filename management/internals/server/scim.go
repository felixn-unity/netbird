package server

import (
	"fmt"

	"github.com/gorilla/mux"
	log "github.com/sirupsen/logrus"

	"github.com/netbirdio/netbird/management/server/scim"
)

// registerSCIMEndpoints mounts the SCIM endpoint when NB_SCIM_TOKEN_SHA256 is set.
// A malformed setting stops the server rather than leaving SCIM half configured.
func (s *BaseServer) registerSCIMEndpoints(apiRouter *mux.Router) error {
	cfg, err := scim.ConfigFromEnv()
	if err != nil {
		return fmt.Errorf("SCIM config: %w", err)
	}
	if cfg == nil {
		return nil
	}

	if err := scim.RegisterRoutes(apiRouter, scim.NewService(s.AccountManager(), *cfg), *cfg); err != nil {
		return err
	}
	log.Infof("SCIM endpoint enabled at %s%s", apiPrefix, scim.PathPrefix)
	return nil
}
