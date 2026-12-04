package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // Keep inventory time zones available without system zoneinfo.
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/accounts"
	"lately/internal/alice"
	"lately/internal/diary"
	"lately/internal/fooddatacentral"
	"lately/internal/habits"
	"lately/internal/healthweight"
	"lately/internal/httpapi"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
	"lately/internal/openfoodfacts"
	"lately/internal/wellbeing"
)

const (
	mcpReadHashSetting            = "DAILY_MCP_READ_TOKEN_SHA256"
	mcpWriteHashSetting           = "DAILY_MCP_WRITE_TOKEN_SHA256"
	mcpOAuthResourceSetting       = "DAILY_MCP_OAUTH_RESOURCE_URL"
	mcpOAuthTunnelSetting         = "DAILY_MCP_OAUTH_TUNNEL_ID"
	mcpOAuthClientSetting         = "DAILY_MCP_OAUTH_CLIENT_ID"
	mcpOAuthAdditionalSetting     = "DAILY_MCP_OAUTH_ADDITIONAL_CLIENT_IDS"
	mcpOAuthSubjectSetting        = "DAILY_MCP_OAUTH_SUBJECT"
	webOriginSetting              = "DAILY_WEB_ORIGIN"
	openFoodFactsUserAgentSetting = "DAILY_OPEN_FOOD_FACTS_USER_AGENT"
	foodDataCentralAPIKeySetting  = "DAILY_FOOD_DATA_CENTRAL_API_KEY"
	telegramBotTokenSetting       = "DAILY_TELEGRAM_BOT_TOKEN"
	inventoryTimezoneSetting      = "DAILY_INVENTORY_TIMEZONE"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	databaseURL := os.Getenv("DAILY_DATABASE_URL")
	if databaseURL == "" {
		return errors.New("set DAILY_DATABASE_URL")
	}
	addr := os.Getenv("DAILY_HTTP_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("DAILY_HTTP_ADDR must be a loopback address with a port")
	}
	stockLocation, err := loadInventoryLocation(os.Getenv(inventoryTimezoneSetting))
	if err != nil {
		return err
	}
	var externalNutrients []nutrition.ExternalNutrientSource
	if userAgent := os.Getenv(openFoodFactsUserAgentSetting); userAgent != "" {
		client, err := openfoodfacts.New(userAgent)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", openFoodFactsUserAgentSetting, err)
		}
		externalNutrients = append(externalNutrients, client)
	}
	if apiKey := os.Getenv(foodDataCentralAPIKeySetting); apiKey != "" {
		client, err := fooddatacentral.New(apiKey)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", foodDataCentralAPIKeySetting, err)
		}
		externalNutrients = append(externalNutrients, client)
	}
	authMode := os.Getenv("DAILY_AUTH_MODE")
	telegramVerifier, err := configuredTelegramVerifier(authMode, os.Getenv(telegramBotTokenSetting))
	if err != nil {
		return err
	}
	mcpReadHash, err := localMCPTokenHash(authMode, mcpReadHashSetting, os.Getenv(mcpReadHashSetting))
	if err != nil {
		return err
	}
	mcpWriteHash, err := localMCPTokenHash(authMode, mcpWriteHashSetting, os.Getenv(mcpWriteHashSetting))
	if err != nil {
		return err
	}
	mcpResource, mcpClientID := os.Getenv(mcpOAuthResourceSetting), os.Getenv(mcpOAuthClientSetting)
	mcpSubject := os.Getenv(mcpOAuthSubjectSetting)
	appClientID := os.Getenv("DAILY_OIDC_CLIENT_ID")
	mcpClientIDs, err := configuredMCPOAuthClientIDs(authMode, mcpResource, mcpClientID, os.Getenv(mcpOAuthAdditionalSetting), appClientID, mcpSubject)
	if err != nil {
		return err
	}
	configuredResource, err := configuredMCPOAuthResource(mcpResource, os.Getenv(mcpOAuthTunnelSetting))
	if err != nil {
		return err
	}
	webOrigin, err := mcpauth.ParseWebOrigin(os.Getenv(webOriginSetting))
	if err != nil {
		return fmt.Errorf("%s: %w", webOriginSetting, err)
	}
	issuer := os.Getenv("DAILY_OIDC_ISSUER")
	aliceBinding := alice.Binding{
		Issuer: issuer, Resource: os.Getenv(aliceOAuthResourceSetting),
		ClientID: os.Getenv(aliceOAuthClientSetting), SkillID: os.Getenv(aliceSkillSetting),
	}
	if err := validateAliceSettings(authMode, aliceBinding, appClientID, mcpClientIDs...); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	verifier, devAccount, err := accountVerifier(ctx)
	if err != nil {
		return err
	}
	var mcpVerifier *mcpauth.Verifier
	if configuredResource.Audience() != "" {
		mcpVerifier, err = configuredResource.NewVerifierForClients(ctx, issuer, mcpClientIDs, nil)
		if err != nil {
			return err
		}
	}
	var aliceVerifier *mcpauth.Verifier
	if aliceBinding.Resource != "" {
		aliceVerifier, err = mcpauth.NewAliceVerifier(ctx, issuer, aliceBinding.Resource, aliceBinding.ClientID, nil)
		if err != nil {
			return err
		}
	}
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	defer pool.Close()
	store := nutrition.NewStoreWithStockLocation(pool, stockLocation)
	processNutrientSearch := store.ProcessNextNutrientSearch
	if len(externalNutrients) > 0 {
		processNutrientSearch = func(ctx context.Context) (bool, error) {
			return store.ProcessNextExternalNutrientSearch(ctx, externalNutrients...)
		}
	}
	if err := store.Migrate(ctx); err != nil {
		return errors.New("could not connect to or migrate the development database")
	}
	habitStore := habits.NewStore(pool)
	if err := habitStore.Migrate(ctx); err != nil {
		return errors.New("could not migrate the habits database")
	}
	diaryStore := diary.NewStore(pool)
	if err := diaryStore.Migrate(ctx); err != nil {
		return errors.New("could not migrate the diary database")
	}
	wellbeingStore := wellbeing.NewStore(pool)
	if err := wellbeingStore.Migrate(ctx); err != nil {
		return errors.New("could not migrate the wellbeing database")
	}
	weightStore := healthweight.NewStore(pool)
	if err := weightStore.Migrate(ctx); err != nil {
		return errors.New("could not migrate the health weight database")
	}
	if devAccount != "" {
		if err := store.EnsureAccount(ctx, devAccount); err != nil {
			return errors.New("could not prepare the development account")
		}
	}
	mux := http.NewServeMux()
	sessions := accounts.NewService(pool, verifier, devAccount)
	mux.Handle("/", httpapi.NewHandlerWithWellbeing(store, sessions, habitStore, diaryStore, wellbeingStore, externalNutrients...))
	weightHandler := httpapi.NewWeightHandler(weightStore, sessions)
	mux.Handle(httpapi.WeightPath, weightHandler)
	mux.Handle(httpapi.WeightSyncPath, weightHandler)
	if telegramVerifier != nil {
		mux.Handle(httpapi.TelegramLinkPath, httpapi.NewTelegramLinkHandler(sessions, telegramVerifier))
	}
	if aliceVerifier != nil {
		grants := alice.NewGrantStore(pool)
		if err := grants.Migrate(ctx); err != nil {
			return errors.New("could not migrate the Alice grants database")
		}
		handler := httpapi.NewAliceHandler(sessions, aliceVerifier, grants, aliceBinding)
		mux.Handle(httpapi.AliceGrantPath, handler)
		mux.Handle(httpapi.AliceWebhookPath, handler)
	}
	if mcpReadHash != nil || mcpWriteHash != nil {
		mux.Handle("/mcp", httpapi.NewMealMCPHandler(store, devAccount, mcpReadHash, mcpWriteHash))
	}
	if mcpVerifier != nil {
		var resolver httpapi.OAuthMCPGrantResolver
		if mcpSubject != "" {
			binding := mcpauth.GrantBinding{
				Issuer:   issuer,
				Subject:  mcpSubject,
				ClientID: mcpClientID,
				Resource: configuredResource.Audience(),
			}
			grants := mcpauth.NewGrantStore(pool)
			resolver = ownerGrantResolver{subject: mcpSubject, store: grants}
			mux.Handle(httpapi.MCPGrantPath, httpapi.NewMCPGrantManagementHandler(sessions, binding, grants))
			mux.Handle(httpapi.MCPDiaryGrantPath, httpapi.NewMCPDiaryGrantManagementHandler(sessions, binding, grants))
			mux.Handle(httpapi.MCPHabitsGrantPath, httpapi.NewMCPHabitsGrantManagementHandler(sessions, binding, grants))
			mux.Handle(httpapi.MCPWeightGrantPath, httpapi.NewMCPWeightGrantManagementHandler(sessions, binding, grants))
			mux.Handle(httpapi.MCPConnectionsPath, httpapi.NewMCPConnectionsHandler(sessions, issuer, mcpSubject, mcpClientIDs, grants))
			bindings := make(map[string]mcpauth.GrantBinding, len(mcpClientIDs))
			for _, clientID := range mcpClientIDs {
				clientBinding := binding
				clientBinding.ClientID = clientID
				bindings[clientID] = clientBinding
			}
			connectionManagement := httpapi.NewMCPConnectionManagementHandler(sessions, bindings, grants)
			mux.Handle(httpapi.MCPConnectionGrantPath, connectionManagement)
			mux.Handle(httpapi.MCPConnectionDiaryGrantPath, connectionManagement)
		}
		oauthMCP, err := httpapi.NewOAuthMCPHandlerForResource(store, configuredResource, issuer, mcpVerifier, resolver, httpapi.OAuthMCPOptions{
			DiaryStore: diaryStore, HabitStore: habitStore, WeightStore: weightStore, WebOrigin: webOrigin,
		})
		if err != nil {
			return err
		}
		mux.Handle("/mcp", oauthMCP)
		mux.Handle(httpapi.MCPOAuthMetadataPath, oauthMCP)
	}
	server := &http.Server{
		Handler: mux,

		// The local API handles small JSON requests. Bound the time it can
		// spend reading a request, writing a reply or waiting for the next one.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       time.Minute,
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	stop, release := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		runNutrientSearchWorker(stop, processNutrientSearch, nutrientSearchPollInterval)
	}()
	defer func() {
		// Stop the worker before the database pool closes, including on a serve error.
		release()
		<-workerDone
	}()
	shutdown := make(chan error, 1)
	go func() {
		<-stop.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdown <- server.Shutdown(ctx)
	}()
	log.Printf("API listening on %s", listener.Addr())
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return <-shutdown
	}
	return err
}

type ownerGrantResolver struct {
	subject string
	store   httpapi.OAuthMCPGrantResolver
}

func (r ownerGrantResolver) Resolve(ctx context.Context, resource string, principal mcpauth.Principal) (mcpauth.Grant, error) {
	if principal.Subject != r.subject {
		return mcpauth.Grant{}, mcpauth.ErrGrantDenied
	}
	return r.store.Resolve(ctx, resource, principal)
}

func configuredMCPOAuthResource(upstreamURL, tunnelID string) (mcpauth.MCPResource, error) {
	if upstreamURL == "" {
		if tunnelID != "" {
			return mcpauth.MCPResource{}, fmt.Errorf("%s requires the MCP OAuth profile", mcpOAuthTunnelSetting)
		}
		return mcpauth.MCPResource{}, nil
	}
	resource, err := mcpauth.NewMCPResource(upstreamURL, tunnelID)
	if err != nil {
		return mcpauth.MCPResource{}, fmt.Errorf("%s and %s: %w", mcpOAuthResourceSetting, mcpOAuthTunnelSetting, err)
	}
	return resource, nil
}

func configuredMCPOAuthClientIDs(authMode, resource, primaryClientID, additionalClientIDs, appClientID, subject string) ([]string, error) {
	if resource == "" && primaryClientID == "" {
		if additionalClientIDs != "" {
			return nil, fmt.Errorf("%s requires the MCP OAuth profile", mcpOAuthAdditionalSetting)
		}
		if subject != "" {
			return nil, fmt.Errorf("%s requires the MCP OAuth profile", mcpOAuthSubjectSetting)
		}
		return nil, nil
	}
	if authMode != "oidc" {
		return nil, fmt.Errorf("%s and %s require OIDC authentication", mcpOAuthResourceSetting, mcpOAuthClientSetting)
	}
	if resource == "" || primaryClientID == "" {
		return nil, fmt.Errorf("set both %s and %s", mcpOAuthResourceSetting, mcpOAuthClientSetting)
	}
	if _, err := mcpauth.ParseResourceURL(resource); err != nil {
		return nil, fmt.Errorf("%s: %w", mcpOAuthResourceSetting, err)
	}
	if !mcpauth.ValidOAuthClientID(primaryClientID) || primaryClientID == appClientID {
		return nil, fmt.Errorf("%s must name a valid separate OAuth client", mcpOAuthClientSetting)
	}
	if subject != "" && !mcpauth.ValidGrantSubject(subject) {
		return nil, fmt.Errorf("%s must be a valid OAuth subject", mcpOAuthSubjectSetting)
	}

	clientIDs := []string{primaryClientID}
	if additionalClientIDs == "" {
		return clientIDs, nil
	}
	var additional []string
	if err := json.Unmarshal([]byte(additionalClientIDs), &additional); err != nil || additional == nil {
		return nil, fmt.Errorf("%s must be a JSON array of OAuth client IDs", mcpOAuthAdditionalSetting)
	}
	seen := map[string]struct{}{primaryClientID: {}, appClientID: {}}
	for _, clientID := range additional {
		if !mcpauth.ValidOAuthClientID(clientID) {
			return nil, fmt.Errorf("%s must contain valid OAuth client IDs", mcpOAuthAdditionalSetting)
		}
		if _, exists := seen[clientID]; exists {
			return nil, fmt.Errorf("%s must contain distinct OAuth client IDs separate from the primary and app clients", mcpOAuthAdditionalSetting)
		}
		seen[clientID] = struct{}{}
	}
	return append(clientIDs, additional...), nil
}

func loadInventoryLocation(name string) (*time.Location, error) {
	if name == "" {
		return time.UTC, nil
	}
	invalid := errors.New(inventoryTimezoneSetting + " must be an IANA time zone name")
	// These entries can be machine-specific or use a different clock than civil time.
	switch name {
	case "Local", "localtime", "posixrules", "tzdata.zi":
		return nil, invalid
	}
	if strings.TrimSpace(name) != name || strings.HasPrefix(name, "posix/") || strings.HasPrefix(name, "right/") {
		return nil, invalid
	}
	location, err := time.LoadLocation(name)
	if err != nil {
		return nil, invalid
	}
	return location, nil
}

func localMCPTokenHash(authMode, setting, encoded string) (*[sha256.Size]byte, error) {
	if encoded == "" {
		return nil, nil
	}
	if authMode != "development" {
		return nil, fmt.Errorf("%s requires development authentication", setting)
	}
	var hash [sha256.Size]byte
	if len(encoded) != 2*len(hash) {
		return nil, fmt.Errorf("%s must be a 64-character hex digest", setting)
	}
	if _, err := hex.Decode(hash[:], []byte(encoded)); err != nil {
		return nil, fmt.Errorf("%s must be a 64-character hex digest", setting)
	}
	return &hash, nil
}

func configuredTelegramVerifier(authMode, botToken string) (*accounts.TelegramInitDataVerifier, error) {
	if botToken == "" {
		return nil, nil
	}
	if authMode != "oidc" {
		return nil, fmt.Errorf("%s requires OIDC authentication", telegramBotTokenSetting)
	}
	if strings.ContainsFunc(botToken, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, fmt.Errorf("%s must not contain whitespace or control characters", telegramBotTokenSetting)
	}
	return accounts.NewTelegramInitDataVerifier(botToken)
}

func accountVerifier(ctx context.Context) (accounts.Verifier, string, error) {
	devToken := os.Getenv("DAILY_DEV_TOKEN")
	issuer := os.Getenv("DAILY_OIDC_ISSUER")
	clientID := os.Getenv("DAILY_OIDC_CLIENT_ID")
	switch os.Getenv("DAILY_AUTH_MODE") {
	case "development":
		if issuer != "" || clientID != "" {
			return nil, "", errors.New("remove the OIDC settings when using development authentication")
		}
		verifier, err := accounts.NewDevVerifier(devToken)
		return verifier, "local-development", err
	case "oidc":
		if devToken != "" {
			return nil, "", errors.New("remove DAILY_DEV_TOKEN when using OIDC authentication")
		}
		verifier, err := accounts.NewOIDCVerifier(ctx, issuer, clientID)
		return verifier, "", err
	default:
		return nil, "", errors.New("set DAILY_AUTH_MODE to development or oidc")
	}
}
