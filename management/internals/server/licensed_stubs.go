package server

import (
	"net/http"

	"github.com/gorilla/mux"

	"github.com/netbirdio/netbird/shared/management/http/util"
)

// registerLicensedStubs answers the read endpoints of the dashboard's licensed
// screens with empty results. With NETBIRD_LICENSED=true the stock dashboard
// calls them, and a 404 shows as an error toast on unrelated pages. Nothing
// behind them exists in this fork, so empty is the truthful answer.
func registerLicensedStubs(router *mux.Router) {
	emptyList := func(w http.ResponseWriter, r *http.Request) {
		util.WriteJSONObject(r.Context(), w, []struct{}{})
	}
	emptyMap := func(w http.ResponseWriter, r *http.Request) {
		util.WriteJSONObject(r.Context(), w, map[string]string{})
	}

	router.HandleFunc("/integrations/notifications/channels", emptyList).Methods(http.MethodGet, http.MethodOptions)
	router.HandleFunc("/integrations/notifications/types", emptyMap).Methods(http.MethodGet, http.MethodOptions)
	router.HandleFunc("/integrations/event-streaming", emptyList).Methods(http.MethodGet, http.MethodOptions)
	router.HandleFunc("/peers/edr/bypassed", emptyList).Methods(http.MethodGet, http.MethodOptions)
}
