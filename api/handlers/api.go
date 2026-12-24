package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/linesmerrill/police-cad-api/models"
	"github.com/stripe/stripe-go/v82"

	"github.com/gorilla/mux"
	"go.uber.org/zap"

	"github.com/linesmerrill/police-cad-api/api"
	"github.com/linesmerrill/police-cad-api/api/scheduler"
	"github.com/linesmerrill/police-cad-api/api/shiftpush"
	"github.com/linesmerrill/police-cad-api/config"
	"github.com/linesmerrill/police-cad-api/databases"
)

// App stores the router and db connection, so it can be reused
type App struct {
	Router    *mux.Router
	DB        databases.CollectionHelper
	Config    config.Config
	dbHelper  databases.DatabaseHelper
	Scheduler *scheduler.Scheduler
}

// New creates a new mux router and all the routes
func (a *App) New() *mux.Router {
	// setup go-guardian for middleware
	m := api.MiddlewareDB{
		DB:         databases.NewUserDatabase(a.dbHelper),
		AfterLogin: NewV1MemberHealer(databases.NewUserDatabase(a.dbHelper), databases.NewCommunityDatabase(a.dbHelper), databases.NewAuditLogDatabase(a.dbHelper)),
	}
	m.SetupGoGuardian(a.dbHelper)

	r := mux.NewRouter()

	ptDB := databases.NewPushTokenDatabase(a.dbHelper)
	alDB := databases.NewAuditLogDatabase(a.dbHelper)
	tlDB := databases.NewToneLogDatabase(a.dbHelper)
	upDB := databases.NewUserPreferencesDatabase(a.dbHelper)
	seDB := databases.NewSubscriptionEventDatabase(a.dbHelper)
	acDB := databases.NewUserActiveCivilianDatabase(a.dbHelper)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := acDB.EnsureIndexes(ctx); err != nil {
			zap.S().Warnw("failed to ensure user_active_civilians indexes", "error", err)
		}
	}()
	sessionDB := databases.NewClockSessionDatabase(a.dbHelper)
	// One event store, shared. The developer surface writes to it and so do
	// the website's own call and warrant handlers — an integration polling
	// "what changed in this community" cares about a call a dispatcher closed
	// in the CAD every bit as much as one it closed itself.
	devEventDB := databases.NewDeveloperEventDatabase(a.dbHelper)
	devAPI := DeveloperAPI{
		AccountDB:   databases.NewDeveloperAccountDatabase(a.dbHelper),
		KeyDB:       databases.NewDeveloperAPIKeyDatabase(a.dbHelper),
		GrantDB:     databases.NewDeveloperGrantDatabase(a.dbHelper),
		UsageDB:     databases.NewDeveloperUsageDatabase(a.dbHelper),
		RateDB:      databases.NewDeveloperRateDatabase(a.dbHelper),
		IdentityDB:  databases.NewPlayerIdentityDatabase(a.dbHelper),
		ClaimCodeDB: databases.NewDeveloperClaimCodeDatabase(a.dbHelper),
		CDB:         databases.NewCommunityDatabase(a.dbHelper),
		UDB:         databases.NewUserDatabase(a.dbHelper),
		ALDB:        alDB,
		CivDB:       databases.NewCivilianDatabase(a.dbHelper),
		VehDB:       databases.NewVehicleDatabase(a.dbHelper),
		FirDB:       databases.NewFirearmDatabase(a.dbHelper),
		LicDB:       databases.NewLicenseDatabase(a.dbHelper),
		CallDB:      databases.NewCallDatabase(a.dbHelper),
		BoloDB:      databases.NewBoloDatabase(a.dbHelper),

		ReportDraftDB:    databases.NewDeveloperReportDraftDatabase(a.dbHelper),
		WarrantDB:        databases.NewWarrantDatabase(a.dbHelper),
		FormTemplateDB:   databases.NewFormTemplateDatabase(a.dbHelper),
		DeptFormToggleDB: databases.NewDepartmentFormToggleDatabase(a.dbHelper),
		ArrestReportDB:   databases.NewArrestReportDatabase(a.dbHelper),
		FormSubmissionDB: databases.NewFormSubmissionDatabase(a.dbHelper),
		FormCounterDB:    databases.NewFormCounterDatabase(a.dbHelper),

		ActivityDB:        databases.NewDeveloperActivityDatabase(a.dbHelper),
		EventDB:           devEventDB,
		WebhookDB:         databases.NewDeveloperWebhookDatabase(a.dbHelper),
		WebhookDeliveryDB: databases.NewDeveloperWebhookDeliveryDatabase(a.dbHelper),
	}
	social := NewSocialAuth(
		databases.NewUserDatabase(a.dbHelper),
		databases.NewAuthIdentityDatabase(a.dbHelper),
		databases.NewPendingVerificationDatabase(a.dbHelper),
		databases.NewPlayerIdentityDatabase(a.dbHelper),
		alDB,
	)
	u := User{DB: databases.NewUserDatabase(a.dbHelper), CDB: databases.NewCommunityDatabase(a.dbHelper), EntDB: databases.NewContentCreatorEntitlementDatabase(a.dbHelper), PTDB: ptDB, ALDB: alDB, UPDB: upDB, SEDB: seDB, ACDB: acDB, SDB: sessionDB, CivDB: databases.NewCivilianDatabase(a.dbHelper)}
	dept := Community{DB: databases.NewCommunityDatabase(a.dbHelper), UDB: databases.NewUserDatabase(a.dbHelper)}
	c := Community{DB: databases.NewCommunityDatabase(a.dbHelper), UDB: databases.NewUserDatabase(a.dbHelper), ADB: databases.NewArchivedCommunityDatabase(a.dbHelper), IDB: databases.NewInviteCodeDatabase(a.dbHelper), UPDB: databases.NewUserPreferencesDatabase(a.dbHelper), CDB: databases.NewCivilianDatabase(a.dbHelper), VDB: databases.NewVehicleDatabase(a.dbHelper), FDB: databases.NewFirearmDatabase(a.dbHelper), DBHelper: a.dbHelper, PTDB: ptDB, ALDB: alDB, TLDB: tlDB, OffDB: databases.NewRpPromoOffenseDatabase(a.dbHelper)}
	civ := Civilian{DB: databases.NewCivilianDatabase(a.dbHelper), UDB: databases.NewUserDatabase(a.dbHelper), CommDB: databases.NewCommunityDatabase(a.dbHelper), IDB: databases.NewInboxItemDatabase(a.dbHelper), SDB: databases.NewClockSessionDatabase(a.dbHelper), ACDB: acDB, ALDB: alDB}
	v := Vehicle{DB: databases.NewVehicleDatabase(a.dbHelper)}
	f := Firearm{DB: databases.NewFirearmDatabase(a.dbHelper)}
	ic := InviteCode{DB: databases.NewInviteCodeDatabase(a.dbHelper), CDB: databases.NewCommunityDatabase(a.dbHelper)}
	l := License{DB: databases.NewLicenseDatabase(a.dbHelper)}
	e := Ems{DB: databases.NewEmsDatabase(a.dbHelper)}

	pv := PendingVerification{PVDB: databases.NewPendingVerificationDatabase(a.dbHelper), UDB: databases.NewUserDatabase(a.dbHelper)}
	w := Warrant{DB: databases.NewWarrantDatabase(a.dbHelper), CDB: databases.NewCommunityDatabase(a.dbHelper), EventDB: devEventDB}
	call := Call{DB: databases.NewCallDatabase(a.dbHelper), EventDB: devEventDB}
	bolo := Bolo{DB: databases.NewBoloDatabase(a.dbHelper)}
	arrestReport := ArrestReport{DB: databases.NewArrestReportDatabase(a.dbHelper), CDB: databases.NewCivilianDatabase(a.dbHelper), CommDB: databases.NewCommunityDatabase(a.dbHelper)}

	// Configurable forms (form templates, versions, department toggles, submissions)
	formTemplateDB := databases.NewFormTemplateDatabase(a.dbHelper)
	formTemplateVersionDB := databases.NewFormTemplateVersionDatabase(a.dbHelper)
	departmentFormToggleDB := databases.NewDepartmentFormToggleDatabase(a.dbHelper)
	formSubmissionDB := databases.NewFormSubmissionDatabase(a.dbHelper)
	formCounterDB := databases.NewFormCounterDatabase(a.dbHelper)
	formTemplate := FormTemplate{
		DB:     formTemplateDB,
		VDB:    formTemplateVersionDB,
		TDB:    departmentFormToggleDB,
		CommDB: databases.NewCommunityDatabase(a.dbHelper),
	}
	departmentFormToggle := DepartmentFormToggle{DB: departmentFormToggleDB, CommDB: databases.NewCommunityDatabase(a.dbHelper)}
	formSubmission := FormSubmission{
		DB:     formSubmissionDB,
		TDB:    formTemplateDB,
		VDB:    formTemplateVersionDB,
		CDB:    formCounterDB,
		UDB:    databases.NewUserDatabase(a.dbHelper),
		CommDB: databases.NewCommunityDatabase(a.dbHelper),
		CallDB: databases.NewCallDatabase(a.dbHelper),
		ARDB:   databases.NewArrestReportDatabase(a.dbHelper),
		CivDB:  databases.NewCivilianDatabase(a.dbHelper),
		VehDB:  databases.NewVehicleDatabase(a.dbHelper),
		FirDB:  databases.NewFirearmDatabase(a.dbHelper),
	}
	s := Spotlight{DB: databases.NewSpotlightDatabase(a.dbHelper)}
	search := Search{UserDB: databases.NewUserDatabase(a.dbHelper), CommDB: databases.NewCommunityDatabase(a.dbHelper)}
	report := Report{RDB: databases.NewReportDatabase(a.dbHelper), DBHelper: a.dbHelper}
	reportAdmin := ReportAdmin{
		RDB:  databases.NewReportDatabase(a.dbHelper),
		CODB: databases.NewContentOffenseDatabase(a.dbHelper),
		UDB:  databases.NewUserDatabase(a.dbHelper),
		CDB:  databases.NewCommunityDatabase(a.dbHelper),

		DBHelper: a.dbHelper,
	}
	cloudinaryHandler := CloudinaryHandler{}
	storage := NewStorage()
	userPrefs := UserPreferences{DB: databases.NewUserPreferencesDatabase(a.dbHelper), UDB: databases.NewUserDatabase(a.dbHelper)}
	betaFeedback := BetaFeedback{DB: databases.NewBetaFeedbackDatabase(a.dbHelper)}
	changelog := Changelog{
		DB:  databases.NewChangelogPostDatabase(a.dbHelper),
		UDB: databases.NewUserDatabase(a.dbHelper),
	}
	countdown := Countdown{DB: databases.NewCountdownDatabase(a.dbHelper)}
	housePromo := HousePromo{DB: databases.NewHousePromoDatabase(a.dbHelper)}
	announcement := Announcement{
		ADB:  databases.NewAnnouncementDatabase(a.dbHelper),
		UDB:  databases.NewUserDatabase(a.dbHelper),
		CDB:  databases.NewCommunityDatabase(a.dbHelper),
		ARDB: databases.NewAnnouncementReadDatabase(a.dbHelper),
	}
	adminHandler := Admin{
		ADB:     databases.NewAdminDatabase(a.dbHelper),
		RDB:     databases.NewAdminResetDatabase(a.dbHelper),
		UDB:     databases.NewUserDatabase(a.dbHelper),
		CDB:     databases.NewCommunityDatabase(a.dbHelper),
		AADB:    databases.NewAdminActivityDatabase(a.dbHelper),
		PVDB:    databases.NewPendingVerificationDatabase(a.dbHelper),
		AuditDB: databases.NewAdminAuditDatabase(a.dbHelper),
		CaseDB:  databases.NewAdminCaseDatabase(a.dbHelper),
		SEDB:    seDB,
	}

	medicalReportHandler := MedicalReport{DB: databases.NewMedicalReportDatabase(a.dbHelper)}
	medicationHandler := Medication{DB: databases.NewMedicationDatabase(a.dbHelper)}
	emsPersonaHandler := EMSPersona{DB: databases.NewEMSPersonaDatabase(a.dbHelper)}
	emsVehicleHandler := EMSVehicle{DB: databases.NewEMSVehicleDatabase(a.dbHelper)}

	// Component and Template handlers
	componentDB := databases.NewComponentDatabase(a.dbHelper)
	templateDB := databases.NewTemplateDatabase(a.dbHelper)

	componentHandler := NewComponent(componentDB)
	templateHandler := NewTemplate(templateDB, componentDB)
	templateMigrationHandler := NewTemplateMigration(templateDB, databases.NewCommunityDatabase(a.dbHelper))
	departmentTemplateHandler := NewDepartmentTemplate(databases.NewCommunityDatabase(a.dbHelper), templateDB)
	emsMedicalHandler := NewEMSMedicalComponent(componentDB, templateDB, databases.NewCommunityDatabase(a.dbHelper))

	// Court case and session handlers
	courtCaseDB := databases.NewCourtCaseDatabase(a.dbHelper)
	courtCaseHandler := CourtCase{
		DB:     courtCaseDB,
		CDB:    databases.NewCivilianDatabase(a.dbHelper),
		ADB:    databases.NewArrestReportDatabase(a.dbHelper),
		SDB:    databases.NewCourtSessionDatabase(a.dbHelper),
		UDB:    databases.NewUserDatabase(a.dbHelper),
		CommDB: databases.NewCommunityDatabase(a.dbHelper),
		IDB:    databases.NewInboxItemDatabase(a.dbHelper),
	}
	// Ensure court-case indexes exist (idempotent). Run async so a slow Mongo
	// doesn't delay startup; log on failure but don't crash.
	go func() {
		ctx, cancel := api.WithQueryTimeout(context.Background())
		defer cancel()
		if err := courtCaseDB.EnsureIndexes(ctx); err != nil {
			zap.S().Warnw("failed to ensure court-case indexes", "error", err)
		}
	}()
	courtSessionHandler := CourtSession{
		DB:     databases.NewCourtSessionDatabase(a.dbHelper),
		CCDB:   databases.NewCourtCaseDatabase(a.dbHelper),
		ChDB:   databases.NewCourtChatDatabase(a.dbHelper),
		UDB:    databases.NewUserDatabase(a.dbHelper),
		CommDB: databases.NewCommunityDatabase(a.dbHelper),
	}

	// Economy handler (clock-in/out, heartbeat, wallet, inbox)
	shiftDB := databases.NewShiftActivityDatabase(a.dbHelper)
	economy := Economy{
		ShiftDB: shiftDB,
		Shift: shiftpush.New(shiftDB, sessionDB,
			databases.NewCommunityDatabase(a.dbHelper), databases.NewCallDatabase(a.dbHelper)),

		SDB:    sessionDB,
		IDB:    databases.NewInboxItemDatabase(a.dbHelper),
		CivDB:  databases.NewCivilianDatabase(a.dbHelper),
		CommDB: databases.NewCommunityDatabase(a.dbHelper),
		ACDB:   acDB,
		UDB:    databases.NewUserDatabase(a.dbHelper),
		ALDB:   alDB,
	}

	// healthchex
	r.HandleFunc("/health", healthCheckHandler)
	r.HandleFunc("/health/scheduler", a.schedulerHealthHandler).Methods("GET")

	// Discord bot liveness. Registered here, beside the other health routes
	// and before the versioned subrouters, so both endpoints sit outside
	// api.Middleware and outside the user-agent gateway: an external uptime
	// monitor must be able to poll the status endpoint with no credentials,
	// and the bot must be able to post a heartbeat without a user session.
	// The write endpoint authenticates itself with a dedicated secret instead
	// (see bothealth.go).
	botHealthHandler := BotHealth{DB: databases.NewBotHealthDatabase(a.dbHelper)}
	r.HandleFunc("/health/discord-bot", botHealthHandler.StatusHandler).Methods("GET")
	r.HandleFunc("/health/discord-bot/heartbeat", botHealthHandler.HeartbeatHandler).Methods("POST")

	apiCreate := r.PathPrefix("/api/v1").Subrouter()
	apiV2 := r.PathPrefix("/api/v2").Subrouter()

	// Pending-deletion gate: any request whose matched route carries a
	// community_id / communityId var is short-circuited with a 410 if the
	// community is currently in pending-deletion state. Closes the race where
	// an owner soft-deletes a community while members are actively using it.
	pendingGate := CommunityPendingGate(databases.NewCommunityDatabase(a.dbHelper))
	apiCreate.Use(pendingGate)
	apiV2.Use(pendingGate)

	// The Developer API: third-party keys, on their own subrouter with their
	// own authentication. See docs/DEVELOPER_API.md.
	//
	// A separate subrouter rather than routes on apiCreate, so the middleware
	// below is the only way in and cannot be bypassed by a route someone adds
	// to the wrong router. It deliberately does NOT use api.Middleware: a
	// website or mobile credential must not authenticate here, and a developer
	// key must not authenticate there.
	//
	// The pending-deletion gate is not attached either. It keys off a
	// communityId route variable and 410s, while the developer surface answers
	// a deleted community with its own 403 from ResolveCommunity, which says
	// something a third-party integration can act on.
	devRouter := r.PathPrefix("/api/v1/dev").Subrouter()
	devRouter.Use(devAPI.RequireDeveloperAPIKey)

	// No scope needed: a key with the wrong scopes still has to be able to
	// find out what it does hold.
	devRouter.Handle("/whoami", http.HandlerFunc(devAPI.DevWhoamiHandler)).Methods("GET")
	devRouter.Handle("/communities", devAPI.RequireScope(models.ScopeCommunityRead, devAPI.DevListCommunitiesHandler)).Methods("GET")
	devRouter.Handle("/communities", devAPI.RequireScope(models.ScopeCommunitiesProvision, devAPI.DevCreateCommunityHandler)).Methods("POST")

	// Player provisioning. A mod names a player by their game identifier; it
	// never sends us an LPC user id or an email, because both would be values
	// the mod controls.
	devRouter.Handle("/players", devAPI.RequireScope(models.ScopePlayersProvision, devAPI.DevUpsertPlayerHandler)).Methods("POST")
	devRouter.Handle("/players/{provider}/{identifier}", devAPI.RequireScope(models.ScopePlayersProvision, devAPI.DevGetPlayerHandler)).Methods("GET")
	devRouter.Handle("/players/{provider}/{identifier}/claim-code", devAPI.RequireScope(models.ScopePlayersProvision, devAPI.DevIssueClaimCodeHandler)).Methods("POST")

	// Membership, driven from inside the game. Every write names an acting
	// player, and the permission check runs against that player exactly as the
	// website would run it against a signed-in user, so a key can never grant
	// more than the player it acts for.
	devRouter.Handle("/communities/{communityId}/members", devAPI.RequireScope(models.ScopeMembersRead, devAPI.DevListMembersHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/members", devAPI.RequireScope(models.ScopeMembersWrite, devAPI.DevAddMemberHandler)).Methods("POST")
	devRouter.Handle("/communities/{communityId}/members/{playerRef}", devAPI.RequireScope(models.ScopeMembersWrite, devAPI.DevUpdateMemberHandler)).Methods("PATCH")
	devRouter.Handle("/communities/{communityId}/members/{playerRef}", devAPI.RequireScope(models.ScopeMembersWrite, devAPI.DevRemoveMemberHandler)).Methods("DELETE")
	devRouter.Handle("/communities/{communityId}/members/{playerRef}/approve", devAPI.RequireScope(models.ScopeMembersWrite, devAPI.DevApproveMemberHandler)).Methods("POST")

	// Community reference data, so a mod can discover ids rather than hardcode
	// them per community and break when an owner edits one.
	devRouter.Handle("/communities/{communityId}/departments", devAPI.RequireScope(models.ScopeCommunityRead, devAPI.DevListDepartmentsHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/ten-codes", devAPI.RequireScope(models.ScopeCommunityRead, devAPI.DevListTenCodesHandler)).Methods("GET")

	// The live CAD surface. The bulk status endpoint is the one a FiveM server
	// should use on a tick: one call per tick is 60 requests a minute, where a
	// loop over 64 players would be 3,840.
	devRouter.Handle("/communities/{communityId}/units", devAPI.RequireScope(models.ScopeUnitsRead, devAPI.DevListUnitsHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/units/status/bulk", devAPI.RequireScope(models.ScopeUnitsWrite, devAPI.DevBulkSetUnitStatusHandler)).Methods("PUT")
	devRouter.Handle("/communities/{communityId}/units/{playerRef}/status", devAPI.RequireScope(models.ScopeUnitsWrite, devAPI.DevSetUnitStatusHandler)).Methods("PUT")

	devRouter.Handle("/communities/{communityId}/calls", devAPI.RequireScope(models.ScopeCallsRead, devAPI.DevListCallsHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/calls", devAPI.RequireScope(models.ScopeCallsWrite, devAPI.DevCreateCallHandler)).Methods("POST")
	devRouter.Handle("/communities/{communityId}/calls/{callId}/close", devAPI.RequireScope(models.ScopeCallsWrite, devAPI.DevCloseCallHandler)).Methods("POST")

	// Dispatch calls addressed by the integration's own id. This is the shape
	// a game server needs: it reconnects, replays a queue and retries a
	// timeout, and none of that may put a second call on a dispatch board.
	devRouter.Handle("/communities/{communityId}/dispatch/calls", devAPI.RequireScope(models.ScopeCallsWrite, devAPI.DevUpsertCallHandler)).Methods("POST")
	devRouter.Handle("/communities/{communityId}/dispatch/calls/{externalId}", devAPI.RequireScope(models.ScopeCallsRead, devAPI.DevGetCallByExternalIDHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/dispatch/calls/{externalId}/close", devAPI.RequireScope(models.ScopeCallsWrite, devAPI.DevCloseCallByExternalIDHandler)).Methods("POST")

	devRouter.Handle("/communities/{communityId}/bolos", devAPI.RequireScope(models.ScopeBolosRead, devAPI.DevListBolosHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/bolos", devAPI.RequireScope(models.ScopeBolosWrite, devAPI.DevCreateBoloHandler)).Methods("POST")

	// Records a player makes in the game, and the lookups an officer runs on
	// them.
	devRouter.Handle("/communities/{communityId}/civilians", devAPI.RequireScope(models.ScopeCiviliansRead, devAPI.DevSearchCiviliansHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/civilians", devAPI.RequireScope(models.ScopeCiviliansWrite, devAPI.DevCreateCivilianHandler)).Methods("POST")
	devRouter.Handle("/communities/{communityId}/vehicles", devAPI.RequireScope(models.ScopeVehiclesRead, devAPI.DevSearchVehiclesHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/vehicles", devAPI.RequireScope(models.ScopeVehiclesWrite, devAPI.DevCreateVehicleHandler)).Methods("POST")
	devRouter.Handle("/communities/{communityId}/firearms", devAPI.RequireScope(models.ScopeFirearmsRead, devAPI.DevSearchFirearmsHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/firearms", devAPI.RequireScope(models.ScopeFirearmsWrite, devAPI.DevCreateFirearmHandler)).Methods("POST")
	devRouter.Handle("/communities/{communityId}/licenses", devAPI.RequireScope(models.ScopeLicensesWrite, devAPI.DevCreateLicenseHandler)).Methods("POST")

	// Report drafts. There is no route here that files one, and that absence
	// is the design: a draft is a proposal for a person with the community's
	// own permission to act on, and the verb that turns it into a legal record
	// lives on the website. See developer_api_reports.go.
	devRouter.Handle("/communities/{communityId}/reports/drafts", devAPI.RequireScope(models.ScopeReportsRead, devAPI.DevListReportDraftsHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/reports/drafts", devAPI.RequireScope(models.ScopeReportsWrite, devAPI.DevUpsertReportDraftHandler)).Methods("POST")
	devRouter.Handle("/communities/{communityId}/reports/drafts/{externalId}", devAPI.RequireScope(models.ScopeReportsRead, devAPI.DevGetReportDraftHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/reports/drafts/{externalId}", devAPI.RequireScope(models.ScopeReportsWrite, devAPI.DevWithdrawReportDraftHandler)).Methods("DELETE")

	// Warrants. A key can read them and request one; the community's own
	// approval mode decides the request, exactly as it does for a warrant
	// raised on the website. There is no route here to approve, deny or review
	// one. See developer_api_warrants.go.
	devRouter.Handle("/communities/{communityId}/warrants", devAPI.RequireScope(models.ScopeWarrantsRead, devAPI.DevListWarrantsHandler)).Methods("GET")
	devRouter.Handle("/communities/{communityId}/warrants/requests", devAPI.RequireScope(models.ScopeWarrantsWrite, devAPI.DevRequestWarrantHandler)).Methods("POST")
	devRouter.Handle("/communities/{communityId}/warrants/{warrantId}", devAPI.RequireScope(models.ScopeWarrantsRead, devAPI.DevGetWarrantHandler)).Methods("GET")

	// Simulated characters. A key removes its own; an owner removes a key's
	// output from the website, on the first-party route below, which is what
	// they need when the integration has stopped answering.
	devRouter.Handle("/communities/{communityId}/synthetic-records", devAPI.RequireScope(models.ScopePlayersProvision, devAPI.DevCleanupSyntheticRecordsHandler)).Methods("DELETE")

	// This key's own request history. No scope, for the same reason whoami
	// needs none: a key that is being refused has to be able to find out why,
	// and gating the diagnostic would withhold it from exactly the keys that
	// need it. Scoped to the calling key by construction.
	devRouter.Handle("/activity", http.HandlerFunc(devAPI.DevActivityHandler)).Methods("GET")

	// "What changed since I last asked." One cursor read instead of a sweep,
	// over the same events the webhooks deliver — so an integration can move
	// from one to the other without rewriting its handler.
	devRouter.Handle("/communities/{communityId}/changes", devAPI.RequireScope(models.ScopeCommunityRead, devAPI.DevChangesHandler)).Methods("GET")

	// Attachment metadata: a link to something held elsewhere, never bytes,
	// and never a kind of "evidence". See developer_api_attachments.go.
	devRouter.Handle("/communities/{communityId}/reports/drafts/{externalId}/attachments", devAPI.RequireScope(models.ScopeReportsWrite, devAPI.DevAddDraftAttachmentHandler)).Methods("POST")
	devRouter.Handle("/communities/{communityId}/reports/drafts/{externalId}/attachments/{attachmentId}", devAPI.RequireScope(models.ScopeReportsWrite, devAPI.DevRemoveDraftAttachmentHandler)).Methods("DELETE")
	devRouter.Handle("/communities/{communityId}/dispatch/calls/{externalId}/attachments", devAPI.RequireScope(models.ScopeCallsWrite, devAPI.DevAddCallAttachmentHandler)).Methods("POST")

	// Developer API management, on the ordinary authenticated surface. A
	// developer key cannot reach these, so a key can never mint another key,
	// widen its own scopes, or approve itself into a community.
	apiCreate.Handle("/developer/account", http.HandlerFunc(devAPI.GetDeveloperAccountHandler)).Methods("GET")
	// The communities this user belongs to, for the key form's picker. A
	// convenience only: grants are still decided server-side at key creation.
	apiCreate.Handle("/developer/communities", http.HandlerFunc(devAPI.ListDeveloperCommunitiesHandler)).Methods("GET")
	apiCreate.Handle("/developer/account/enable", http.HandlerFunc(devAPI.EnableDeveloperAccountHandler)).Methods("POST")
	apiCreate.Handle("/developer/account/disable", http.HandlerFunc(devAPI.DisableDeveloperAccountHandler)).Methods("POST")
	apiCreate.Handle("/developer/keys", http.HandlerFunc(devAPI.ListDeveloperKeysHandler)).Methods("GET")
	apiCreate.Handle("/developer/keys", http.HandlerFunc(devAPI.CreateDeveloperKeyHandler)).Methods("POST")
	apiCreate.Handle("/developer/keys/{keyId}", http.HandlerFunc(devAPI.GetDeveloperKeyHandler)).Methods("GET")
	// Editing a key in place, so widening or narrowing what it may do does not
	// require issuing a new secret and redeploying whatever holds the old one.
	apiCreate.Handle("/developer/keys/{keyId}", http.HandlerFunc(devAPI.UpdateDeveloperKeyHandler)).Methods("PATCH")
	apiCreate.Handle("/developer/keys/{keyId}", http.HandlerFunc(devAPI.RevokeDeveloperKeyHandler)).Methods("DELETE")
	// One key, several communities. Adding one is checked exactly as binding
	// one at creation is; removing one is immediate and needs no approval.
	apiCreate.Handle("/developer/keys/{keyId}/communities", http.HandlerFunc(devAPI.AddDeveloperKeyCommunityHandler)).Methods("POST")
	apiCreate.Handle("/developer/keys/{keyId}/communities/{communityId}", http.HandlerFunc(devAPI.RemoveDeveloperKeyCommunityHandler)).Methods("DELETE")
	// The whole account's traffic, summed server-side. The console charts this
	// rather than fetching every key's series and adding them up in a browser.
	apiCreate.Handle("/developer/usage", http.HandlerFunc(devAPI.GetDeveloperUsageHandler)).Methods("GET")
	apiCreate.Handle("/developer/keys/{keyId}/rotate", http.HandlerFunc(devAPI.RotateDeveloperKeyHandler)).Methods("POST")
	apiCreate.Handle("/developer/keys/{keyId}/usage", http.HandlerFunc(devAPI.GetDeveloperKeyUsageHandler)).Methods("GET")
	apiCreate.Handle("/developer/keys/{keyId}/activity", http.HandlerFunc(devAPI.ListDeveloperKeyActivityHandler)).Methods("GET")

	// Webhook endpoints, configured per key. The signing secret is shown once
	// on create and once on rotate, like the key itself.
	apiCreate.Handle("/developer/keys/{keyId}/webhooks", http.HandlerFunc(devAPI.ListDeveloperWebhooksHandler)).Methods("GET")
	apiCreate.Handle("/developer/keys/{keyId}/webhooks", http.HandlerFunc(devAPI.CreateDeveloperWebhookHandler)).Methods("POST")
	apiCreate.Handle("/developer/keys/{keyId}/webhooks/{webhookId}", http.HandlerFunc(devAPI.UpdateDeveloperWebhookHandler)).Methods("PATCH")
	apiCreate.Handle("/developer/keys/{keyId}/webhooks/{webhookId}", http.HandlerFunc(devAPI.DeleteDeveloperWebhookHandler)).Methods("DELETE")
	apiCreate.Handle("/developer/keys/{keyId}/webhooks/{webhookId}/rotate", http.HandlerFunc(devAPI.RotateDeveloperWebhookSecretHandler)).Methods("POST")
	apiCreate.Handle("/developer/keys/{keyId}/webhooks/{webhookId}/deliveries", http.HandlerFunc(devAPI.ListDeveloperWebhookDeliveriesHandler)).Methods("GET")

	// Claiming, on the first-party surface only. A developer key cannot reach
	// these: a developer minting a code and redeeming it themselves is exactly
	// what must not be possible.
	apiCreate.Handle("/developer/claim", http.HandlerFunc(devAPI.ClaimProvisionedAccountHandler)).Methods("POST")
	apiCreate.Handle("/developer/claim/discord", http.HandlerFunc(devAPI.DiscordClaimProvisionedAccountHandler)).Methods("POST")

	// Sign in with Google and Apple.
	//
	// On apiCreate rather than its own subrouter, so these sit behind the same
	// gateway secret as the rest of the management surface. The browser never
	// reaches them: the website's server-side proxy does, which is also what
	// establishes the actor on the linking routes.
	//
	// Verify is the only one that does not need an actor — proving who you are
	// is the whole point of it — so it must never read one. It derives the
	// account from the token and nothing else.
	apiCreate.Handle("/auth/social/verify", http.HandlerFunc(social.SocialVerifyHandler)).Methods("POST")
	// The app's own sign-in. Same three outcomes as verify, decided by the
	// same code, plus the bearer token the app authenticates with — which
	// /auth/token cannot give an account that has no password.
	apiCreate.Handle("/auth/social/token", http.HandlerFunc(social.SocialTokenHandler)).Methods("POST")
	apiCreate.Handle("/auth/social/methods", http.HandlerFunc(social.SocialMethodsHandler)).Methods("GET")
	apiCreate.Handle("/auth/social/link", http.HandlerFunc(social.SocialLinkHandler)).Methods("POST")
	apiCreate.Handle("/auth/social/link/request-code", http.HandlerFunc(social.SocialLinkRequestCodeHandler)).Methods("POST")
	apiCreate.Handle("/auth/social/link/confirm", http.HandlerFunc(social.SocialLinkConfirmHandler)).Methods("POST")
	apiCreate.Handle("/auth/social/link/{provider}", http.HandlerFunc(social.SocialUnlinkHandler)).Methods("DELETE")

	// The community owner's side. Route variable is {communityId}, so the
	// pending-deletion gate applies: an owner mid-deletion has no business
	// approving new key access.
	apiCreate.Handle("/developer/community/{communityId}/keys", http.HandlerFunc(devAPI.ListCommunityDeveloperKeysHandler)).Methods("GET")
	apiCreate.Handle("/developer/community/{communityId}/keys/{keyId}/approve", http.HandlerFunc(devAPI.ApproveCommunityDeveloperKeyHandler)).Methods("POST")
	apiCreate.Handle("/developer/community/{communityId}/keys/{keyId}/revoke", http.HandlerFunc(devAPI.RevokeCommunityDeveloperKeyHandler)).Methods("POST")
	// Removing what a key wrote. On the community's side rather than the
	// developer's, because the person who needs it is an owner whose community
	// holds rows from an integration that is no longer answering.
	apiCreate.Handle("/developer/community/{communityId}/keys/{keyId}/records", http.HandlerFunc(devAPI.CleanupCommunityKeyRecordsHandler)).Methods("DELETE")

	// Reviewing a report draft, and filing it. On this surface and not the
	// developer one, gated on the community's own "manage records": filing a
	// report has consequences inside a community, so the only way to do it is
	// to be a person the community trusted with records. A key cannot reach
	// these routes at all, because they are not registered under the developer
	// prefix. See developer_api_report_review.go.
	apiCreate.Handle("/developer/community/{communityId}/report-drafts", http.HandlerFunc(devAPI.ListCommunityReportDraftsHandler)).Methods("GET")
	apiCreate.Handle("/developer/community/{communityId}/report-drafts/{draftId}", http.HandlerFunc(devAPI.GetCommunityReportDraftHandler)).Methods("GET")
	apiCreate.Handle("/developer/community/{communityId}/report-drafts/{draftId}/file", http.HandlerFunc(devAPI.FileCommunityReportDraftHandler)).Methods("POST")
	apiCreate.Handle("/developer/community/{communityId}/report-drafts/{draftId}/reject", http.HandlerFunc(devAPI.RejectCommunityReportDraftHandler)).Methods("POST")

	// Metrics handler (must be after apiV2 is defined)
	metricsHandler := MetricsHandler{}
	apiV2.Handle("/metrics", http.HandlerFunc(metricsHandler.GetMetricsDashboard)).Methods("GET")
	apiV2.Handle("/metrics/summary", http.HandlerFunc(metricsHandler.GetMetricsSummary)).Methods("GET")
	apiV2.Handle("/metrics/route", http.HandlerFunc(metricsHandler.GetRouteMetrics)).Methods("GET")
	apiV2.Handle("/metrics/slow-queries", http.HandlerFunc(metricsHandler.GetSlowQueries)).Methods("GET")
	apiV2.Handle("/metrics/charts", http.HandlerFunc(metricsHandler.GetMetricsCharts)).Methods("GET")

	// Economy v2 routes
	apiV2.Handle("/economy/clock-in", api.Middleware(http.HandlerFunc(economy.ClockInHandler))).Methods("POST")
	apiV2.Handle("/economy/clock-out", api.Middleware(http.HandlerFunc(economy.ClockOutHandler))).Methods("POST")
	apiV2.Handle("/economy/heartbeat", api.Middleware(http.HandlerFunc(economy.HeartbeatHandler))).Methods("POST")
	apiV2.Handle("/economy/session/live-activity", api.Middleware(http.HandlerFunc(economy.RegisterShiftActivityHandler))).Methods("POST")
	apiV2.Handle("/economy/session/active", api.Middleware(http.HandlerFunc(economy.GetActiveSessionHandler))).Methods("GET")
	apiV2.Handle("/economy/session/last-closed", api.Middleware(http.HandlerFunc(economy.GetLastClosedSessionHandler))).Methods("GET")
	apiV2.Handle("/economy/session/{id}", api.Middleware(http.HandlerFunc(economy.GetSessionHandler))).Methods("GET")
	apiV2.Handle("/economy/sessions/civilian/{civilianId}", api.Middleware(http.HandlerFunc(economy.ListSessionsByCivilianHandler))).Methods("GET")
	apiV2.Handle("/economy/transactions/civilian/{civilianId}", api.Middleware(http.HandlerFunc(economy.ListTransactionsHandler))).Methods("GET")
	apiV2.Handle("/economy/wallet/{civilianId}", api.Middleware(http.HandlerFunc(economy.GetWalletHandler))).Methods("GET")
	apiV2.Handle("/economy/inbox", api.Middleware(http.HandlerFunc(economy.ListInboxHandler))).Methods("GET")
	apiV2.Handle("/economy/inbox", api.Middleware(http.HandlerFunc(economy.CreateInboxItemHandler))).Methods("POST")
	apiV2.Handle("/economy/inbox/pending-counts", api.Middleware(http.HandlerFunc(economy.GetInboxPendingCountsHandler))).Methods("GET")
	apiV2.Handle("/economy/inbox/{id}", api.Middleware(http.HandlerFunc(economy.GetInboxItemHandler))).Methods("GET")
	apiV2.Handle("/economy/inbox/{id}/pay", api.Middleware(http.HandlerFunc(economy.PayInboxItemHandler))).Methods("POST")
	apiV2.Handle("/economy/inbox/{id}/dismiss", api.Middleware(http.HandlerFunc(economy.DismissInboxItemHandler))).Methods("POST")
	apiV2.Handle("/economy/inbox/{id}/contest", api.Middleware(http.HandlerFunc(economy.ContestInboxItemHandler))).Methods("POST")
	apiV2.Handle("/economy/inbox/{id}/uphold", api.Middleware(http.HandlerFunc(economy.UpholdInboxItemHandler))).Methods("POST")
	apiV2.Handle("/economy/transfer", api.Middleware(http.HandlerFunc(economy.TransferHandler))).Methods("POST")
	apiV2.Handle("/economy/civilian/{civilianId}/adjust", api.Middleware(http.HandlerFunc(economy.AdjustCivilianBalanceHandler))).Methods("POST")

	ws := r.PathPrefix("/ws").Subrouter()

	apiCreate.Handle("/auth/token", api.Middleware(http.HandlerFunc(m.CreateToken))).Methods("POST")
	// Renewing a session from the session itself, for an account with no
	// password to re-authenticate with. api.Middleware resolves the bearer
	// into the request context; the handler reads the actor from there and
	// from nowhere else.
	apiCreate.Handle("/auth/session/refresh", api.Middleware(http.HandlerFunc(m.RefreshToken))).Methods("POST")
	apiCreate.Handle("/auth/logout", api.Middleware(http.HandlerFunc(api.RevokeToken))).Methods("DELETE")
	apiCreate.Handle("/admin/login", http.HandlerFunc(adminHandler.AdminLoginHandler)).Methods("POST")
	// Admin two-factor authentication (admin_mfa.go).
	apiCreate.Handle("/admin/login/mfa", http.HandlerFunc(adminHandler.AdminLoginMFAHandler)).Methods("POST")
	apiCreate.Handle("/admin/token/refresh", http.HandlerFunc(adminHandler.AdminTokenRefreshHandler)).Methods("POST")
	apiCreate.Handle("/admin/mfa", http.HandlerFunc(adminHandler.AdminMFAStatusHandler)).Methods("GET")
	apiCreate.Handle("/admin/mfa/setup", http.HandlerFunc(adminHandler.AdminMFASetupHandler)).Methods("POST")
	apiCreate.Handle("/admin/mfa/enable", http.HandlerFunc(adminHandler.AdminMFAEnableHandler)).Methods("POST")
	apiCreate.Handle("/admin/mfa/backup-codes", http.HandlerFunc(adminHandler.AdminMFABackupCodesHandler)).Methods("POST")
	apiCreate.Handle("/admin/mfa/disable", http.HandlerFunc(adminHandler.AdminMFADisableHandler)).Methods("POST")
	// Passkeys (admin_passkeys.go).
	apiCreate.Handle("/admin/mfa/passkeys/register/begin", http.HandlerFunc(adminHandler.AdminPasskeyRegisterBeginHandler)).Methods("POST")
	apiCreate.Handle("/admin/mfa/passkeys/register/finish", http.HandlerFunc(adminHandler.AdminPasskeyRegisterFinishHandler)).Methods("POST")
	apiCreate.Handle("/admin/mfa/passkeys/{id}", http.HandlerFunc(adminHandler.AdminPasskeyDeleteHandler)).Methods("DELETE")
	apiCreate.Handle("/admin/login/passkey/begin", http.HandlerFunc(adminHandler.AdminLoginPasskeyBeginHandler)).Methods("POST")
	apiCreate.Handle("/admin/login/passkey/finish", http.HandlerFunc(adminHandler.AdminLoginPasskeyFinishHandler)).Methods("POST")
	apiCreate.Handle("/admin/logout", http.HandlerFunc(adminHandler.AdminLogoutHandler)).Methods("POST")
	apiCreate.Handle("/admin/heartbeat", http.HandlerFunc(adminHandler.AdminHeartbeatHandler)).Methods("POST")
	apiCreate.Handle("/admin/forgot-password", http.HandlerFunc(adminHandler.AdminForgotPasswordHandler)).Methods("POST")
	apiCreate.Handle("/admin/reset-password", http.HandlerFunc(adminHandler.AdminResetPasswordHandler)).Methods("POST")

	// Owner-only financial P&L dashboard (see FINANCE.md). All gated by
	// RequireOwner — the admin doc is re-read on every request. Plaid bank
	// sync is the sole income/expense source for the P&L (cash basis).
	bankTxDB := databases.NewBankTransactionDatabase(a.dbHelper)
	// Ensure the unique index on bank transaction IDs (idempotent). Run async
	// so a slow Mongo doesn't delay startup; log on failure but don't crash.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := bankTxDB.EnsureUniqueTransactionIDIndex(ctx); err != nil {
			zap.S().Warnw("failed to ensure bank_transactions indexes", "error", err)
		}
	}()
	financeHandler := Finance{
		ADB:   databases.NewAdminDatabase(a.dbHelper),
		SEDB:  seDB,
		BTDB:  bankTxDB,
		PSDB:  databases.NewPlaidStateDatabase(a.dbHelper),
		Plaid: newPlaidClientFromEnv(),
		// Owner's transaction tags and merchant rules (finance_tags.go).
		TagDB:  databases.NewFinanceTagDatabase(a.dbHelper),
		RuleDB: databases.NewFinanceTagRuleDatabase(a.dbHelper),
	}
	// Rebuild merchant keys made by an older merchantKey (finance_tags.go).
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		financeHandler.migrateMerchantKeys(ctx)
	}()

	apiCreate.Handle("/admin/finance/summary", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.SummaryHandler))).Methods("GET")
	apiCreate.Handle("/admin/finance/plaid/link-token", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.PlaidLinkTokenHandler))).Methods("POST")
	apiCreate.Handle("/admin/finance/plaid/exchange", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.PlaidExchangeHandler))).Methods("POST")
	apiCreate.Handle("/admin/finance/plaid/sync", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.PlaidSyncHandler))).Methods("POST")
	apiCreate.Handle("/admin/finance/plaid/status", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.PlaidStatusHandler))).Methods("GET")
	apiCreate.Handle("/admin/finance/plaid/disconnect", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.PlaidDisconnectHandler))).Methods("POST")
	apiCreate.Handle("/admin/finance/plaid/update-complete", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.PlaidUpdateCompleteHandler))).Methods("POST")
	apiCreate.Handle("/admin/finance/plaid/sandbox-webhook", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.PlaidSandboxWebhookHandler))).Methods("POST")
	// Plaid webhooks: public, verified by Plaid's signature (finance_plaid_webhook.go).
	apiCreate.Handle("/webhooks/plaid", http.HandlerFunc(financeHandler.PlaidWebhookHandler)).Methods("POST")
	apiCreate.Handle("/admin/finance/transactions", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.ListTransactionsHandler))).Methods("GET")
	apiCreate.Handle("/admin/finance/transactions/{transaction_id}", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.PatchTransactionHandler))).Methods("PATCH")
	apiCreate.Handle("/admin/finance/tags", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.ListTagsHandler))).Methods("GET")
	apiCreate.Handle("/admin/finance/tags", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.CreateTagHandler))).Methods("POST")
	apiCreate.Handle("/admin/finance/tags/{id}", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.PatchTagHandler))).Methods("PATCH")
	apiCreate.Handle("/admin/finance/tags/{id}", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.DeleteTagHandler))).Methods("DELETE")
	apiCreate.Handle("/admin/finance/tag-rules", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.ListTagRulesHandler))).Methods("GET")
	apiCreate.Handle("/admin/finance/tag-rules/{id}", financeHandler.RequireOwner(http.HandlerFunc(financeHandler.DeleteTagRuleHandler))).Methods("DELETE")

	// Admin console routes (moved to appear before general user routes)
	// Search routes (most specific first)
	apiCreate.Handle("/admin/search/users", http.HandlerFunc(adminHandler.AdminUserSearchHandler)).Methods("POST")
	apiCreate.Handle("/admin/search/communities", http.HandlerFunc(adminHandler.AdminCommunitySearchHandler)).Methods("POST")
	apiCreate.Handle("/admin/search/pending-verifications", http.HandlerFunc(adminHandler.AdminPendingVerificationSearchHandler)).Methods("POST")
	apiCreate.Handle("/admin/search/admins", http.HandlerFunc(adminHandler.AdminSearchAdminsHandler)).Methods("POST")

	// Admin user management routes (specific before general)
	apiCreate.Handle("/admin/subscription-events", http.HandlerFunc(adminHandler.AdminSubscriptionEventsSearchHandler)).Methods("GET")
	apiCreate.Handle("/admin/users/{id}/subscription-events", http.HandlerFunc(adminHandler.AdminUserSubscriptionEventsHandler)).Methods("GET")
	// User-centric subscription dashboard (search → detail with live RC + Stripe → 1-button fix).
	apiCreate.Handle("/admin/subscription/users", http.HandlerFunc(adminHandler.AdminSubscriptionUserSearchHandler)).Methods("GET")
	apiCreate.Handle("/admin/subscription/users/{user_id}", http.HandlerFunc(adminHandler.AdminSubscriptionUserDetailHandler)).Methods("GET")
	apiCreate.Handle("/admin/subscription/users/{user_id}/sync", http.HandlerFunc(adminHandler.AdminSubscriptionUserSyncHandler)).Methods("POST")
	// Price-drop V2 rollout: credit app-store-billed users with free time and
	// migrate Stripe subs to the new lower V2 prices (proration credit).
	apiCreate.Handle("/admin/subscription/kickback/apply", http.HandlerFunc(adminHandler.AdminKickbackApplyHandler)).Methods("POST")
	apiCreate.Handle("/admin/subscription/stripe/migrate-to-v2", http.HandlerFunc(adminHandler.AdminStripeMigrateToV2Handler)).Methods("POST")
	apiCreate.Handle("/admin/subscription/stripe/migrate-to-v2/test-email", http.HandlerFunc(adminHandler.AdminStripeMigrateTestEmailHandler)).Methods("POST")
	apiCreate.Handle("/admin/users/{id}/reset-password", http.HandlerFunc(adminHandler.AdminUserResetPasswordHandler)).Methods("POST")
	// What SendGrid did with the member's last reset email. Its own endpoint
	// rather than part of the user payload, which the search results fetch
	// once per row.
	apiCreate.Handle("/admin/users/{id}/reset-email-delivery", http.HandlerFunc(adminHandler.AdminResetEmailDeliveryHandler)).Methods("GET")
	apiCreate.Handle("/admin/users/{id}/reactivate", http.HandlerFunc(adminHandler.AdminUserReactivateHandler)).Methods("POST")
	apiCreate.Handle("/admin/users/{id}/deactivate", http.HandlerFunc(adminHandler.AdminUserDeactivateHandler)).Methods("POST")
	apiCreate.Handle("/admin/users/{id}/verify-email", http.HandlerFunc(adminHandler.AdminVerifyEmailHandler)).Methods("POST")
	apiCreate.Handle("/admin/users/{id}", http.HandlerFunc(adminHandler.AdminUserDetailsHandler)).Methods("GET")
	apiCreate.Handle("/admin/users", http.HandlerFunc(adminHandler.CreateAdminUserHandler)).Methods("POST")

	// Admin case management routes
	apiCreate.Handle("/admin/cases/{id}/steps/{stepName}", http.HandlerFunc(adminHandler.AdminUpdateCaseStepHandler)).Methods("PATCH")
	apiCreate.Handle("/admin/cases/{id}/complete", http.HandlerFunc(adminHandler.AdminCompleteCaseHandler)).Methods("PATCH")
	apiCreate.Handle("/admin/cases/{id}/cancel", http.HandlerFunc(adminHandler.AdminCancelCaseHandler)).Methods("PATCH")
	apiCreate.Handle("/admin/cases/{id}", http.HandlerFunc(adminHandler.AdminGetCaseHandler)).Methods("GET")
	apiCreate.Handle("/admin/cases", http.HandlerFunc(adminHandler.AdminCreateCaseHandler)).Methods("POST")
	apiCreate.Handle("/admin/cases", http.HandlerFunc(adminHandler.AdminListCasesHandler)).Methods("GET")

	// Moderation queue for user-submitted reports. These carry named
	// accusations about real accounts, so unlike the other /admin routes they
	// also require the first-party gateway secret and are proxied by the
	// website rather than called from browser JavaScript.
	apiCreate.Handle("/admin/reports/{reportId}/uphold/preview", http.HandlerFunc(reportAdmin.AdminUpholdPreviewHandler)).Methods("POST")
	apiCreate.Handle("/admin/reports/{reportId}/uphold", http.HandlerFunc(reportAdmin.AdminUpholdReportHandler)).Methods("POST")
	apiCreate.Handle("/admin/reports/{reportId}/dismiss", http.HandlerFunc(reportAdmin.AdminDismissReportHandler)).Methods("POST")
	apiCreate.Handle("/admin/reports/{reportId}/escalate", http.HandlerFunc(reportAdmin.AdminEscalateReportHandler)).Methods("POST")
	apiCreate.Handle("/admin/reports/{reportId}/reopen", http.HandlerFunc(reportAdmin.AdminReopenReportHandler)).Methods("POST")
	apiCreate.Handle("/admin/reports/{reportId}/remove-content", http.HandlerFunc(reportAdmin.AdminRemoveReportedContentHandler)).Methods("POST")
	apiCreate.Handle("/admin/reports/{reportId}", http.HandlerFunc(reportAdmin.AdminGetReportHandler)).Methods("GET")
	apiCreate.Handle("/admin/reports", http.HandlerFunc(reportAdmin.AdminListReportsHandler)).Methods("GET")
	// Read-only look at a community's public presentation, for judging
	// "they copied my community" reports. {id}, not {communityId}: the
	// pending-deletion gate would 410 a community already being deleted.
	apiCreate.Handle("/admin/community-preview/{id}", http.HandlerFunc(reportAdmin.AdminCommunityPreviewHandler)).Methods("GET")
	apiCreate.Handle("/admin/offenses/{offenseId}/reverse", http.HandlerFunc(reportAdmin.AdminReverseOffenseHandler)).Methods("POST")

	// Admin community management routes
	apiCreate.Handle("/admin/communities/{id}/transfer-ownership", http.HandlerFunc(adminHandler.AdminTransferOwnershipHandler)).Methods("POST")
	apiCreate.Handle("/admin/communities/{id}/remove-member", http.HandlerFunc(adminHandler.AdminRemoveMemberHandler)).Methods("POST")
	apiCreate.Handle("/admin/communities/{id}/roles", http.HandlerFunc(adminHandler.AdminGetCommunityRolesHandler)).Methods("GET")
	apiCreate.Handle("/admin/communities/{id}/sync-schema", http.HandlerFunc(adminHandler.AdminSyncCommunitySchemaHandler)).Methods("POST")
	apiCreate.Handle("/admin/communities/{community_id}/restore-pending-deletion", http.HandlerFunc(c.RestoreCommunityPendingDeletionHandler)).Methods("POST")
	apiCreate.Handle("/admin/communities/{community_id}/force-delete", http.HandlerFunc(c.ForceDeleteCommunityHandler)).Methods("POST")
	// Admin-only smoke test for the cron-alert Discord webhook. POST with
	// { currentUser: { roles: ["admin"] } } in the body. Returns JSON.
	apiCreate.Handle("/admin/test-cron-alert", http.HandlerFunc(c.TestCronAlertHandler)).Methods("POST")
	apiCreate.Handle("/admin/communities/{id}", http.HandlerFunc(adminHandler.AdminCommunityDetailsHandler)).Methods("GET")

	// Admin management routes (specific before general)
	apiCreate.Handle("/admin/admins/count", http.HandlerFunc(adminHandler.AdminGetAdminCountHandler)).Methods("GET")
	apiCreate.Handle("/admin/admins/{id}/activity", http.HandlerFunc(adminHandler.AdminGetActivityHandler)).Methods("POST")
	apiCreate.Handle("/admin/admins/{id}/profile", http.HandlerFunc(adminHandler.AdminUpdateProfileHandler)).Methods("PATCH")
	apiCreate.Handle("/admin/admins/{id}/link-lpc", http.HandlerFunc(adminHandler.AdminLinkLPCAccountHandler)).Methods("POST")
	apiCreate.Handle("/admin/admins/{id}/unlink-lpc", http.HandlerFunc(adminHandler.AdminUnlinkLPCAccountHandler)).Methods("POST")
	apiCreate.Handle("/admin/admins/{id}/linked-lpc", http.HandlerFunc(adminHandler.AdminGetLinkedLPCAccountHandler)).Methods("GET")
	apiCreate.Handle("/admin/admins/{id}/roles", http.HandlerFunc(adminHandler.AdminChangeRolesHandler)).Methods("PUT")
	apiCreate.Handle("/admin/admins/{id}", http.HandlerFunc(adminHandler.AdminUpdateLastLoginHandler)).Methods("PATCH")
	apiCreate.Handle("/admin/admins/{id}", http.HandlerFunc(adminHandler.AdminGetAdminDetailsHandler)).Methods("GET")
	apiCreate.Handle("/admin/admins/{id}", http.HandlerFunc(adminHandler.AdminDeleteAdminHandler)).Methods("DELETE")
	apiCreate.Handle("/admin/admins", http.HandlerFunc(adminHandler.AdminGetAllAdminsHandler)).Methods("POST")

	// Admin RP server promotion moderation routes (specific before general)
	apiCreate.Handle("/admin/rp-promos/offenses/{id}/reverse", http.HandlerFunc(c.AdminReverseRpPromoOffenseHandler)).Methods("POST")
	apiCreate.Handle("/admin/rp-promos/flagged-count", http.HandlerFunc(c.AdminRpPromoFlaggedCountHandler)).Methods("POST")
	apiCreate.Handle("/admin/rp-promos/offenses", http.HandlerFunc(c.AdminListRpPromoOffensesHandler)).Methods("POST")
	apiCreate.Handle("/admin/rp-promos/ban/preview", http.HandlerFunc(c.AdminRpPromoBanPreviewHandler)).Methods("POST")
	apiCreate.Handle("/admin/rp-promos/ban/test-email", http.HandlerFunc(c.AdminRpPromoBanTestEmailHandler)).Methods("POST")
	apiCreate.Handle("/admin/rp-promos/ban", http.HandlerFunc(c.AdminRpPromoBanHandler)).Methods("POST")
	apiCreate.Handle("/admin/rp-promos/delete", http.HandlerFunc(c.AdminDeleteRpPromoHandler)).Methods("POST")
	apiCreate.Handle("/admin/rp-promos", http.HandlerFunc(c.AdminListRpPromosHandler)).Methods("POST")

	// Other admin routes
	apiCreate.Handle("/admin/send-reset-email", http.HandlerFunc(adminHandler.SendAdminResetEmailHandler)).Methods("POST")
	apiCreate.Handle("/admin/send-email", http.HandlerFunc(adminHandler.AdminSendEmailHandler)).Methods("POST")

	// Admin activity tracking routes
	apiCreate.Handle("/admin/activity/log", http.HandlerFunc(adminHandler.AdminActivityLogHandler)).Methods("POST")

	apiCreate.Handle("/verify/send-verification-code", http.HandlerFunc(pv.CreatePendingVerificationHandler)).Methods("POST")
	apiCreate.Handle("/verify/verify-code", http.HandlerFunc(pv.VerifyCodeHandler)).Methods("POST")
	apiCreate.Handle("/verify/resend-verification-code", http.HandlerFunc(pv.ResendVerificationCodeHandler)).Methods("POST")

	// Unauthenticated forgot-password (6-digit code) flow.
	apiCreate.Handle("/user/forgot-password/request-code", http.HandlerFunc(pv.ForgotPasswordRequestCodeHandler)).Methods("POST")
	apiCreate.Handle("/user/forgot-password/verify-code", http.HandlerFunc(pv.ForgotPasswordVerifyCodeHandler)).Methods("POST")
	apiCreate.Handle("/user/forgot-password/reset", http.HandlerFunc(pv.ForgotPasswordResetHandler)).Methods("POST")

	apiCreate.Handle("/community", api.Middleware(http.HandlerFunc(c.CreateCommunityHandler))).Methods("POST")
	apiCreate.Handle("/community/subscribe", api.Middleware(http.HandlerFunc(c.SubscribeCommunityHandler))).Methods("POST")
	apiCreate.Handle("/community/cancel-subscription", api.Middleware(http.HandlerFunc(c.CancelCommunitySubscriptionHandler))).Methods("POST")
	apiCreate.Handle("/community/join", api.Middleware(http.HandlerFunc(c.JoinCommunityHandler))).Methods("POST")
	apiCreate.Handle("/community/invite/{invite_code}", api.Middleware(http.HandlerFunc(c.GetInviteCodeHandler))).Methods("GET")
	apiCreate.Handle("/community/{community_id}", api.Middleware(http.HandlerFunc(c.CommunityHandler))).Methods("GET")
	apiCreate.Handle("/community/{community_id}", api.Middleware(http.HandlerFunc(c.UpdateCommunityFieldHandler))).Methods("PATCH")
	apiCreate.Handle("/community/{community_id}", api.Middleware(http.HandlerFunc(c.DeleteCommunityByIDHandler))).Methods("DELETE")
	apiCreate.Handle("/community/{user_id}/subscriptions", api.Middleware(http.HandlerFunc(c.GetCommunityUserSubscriptions))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/members/search", api.Middleware(http.HandlerFunc(c.SearchCommunityMembersHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/members", api.Middleware(http.HandlerFunc(c.CommunityMembersHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/members/bulk-remove", api.Middleware(http.HandlerFunc(u.BulkRemoveCommunityMembersHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/civilians/bulk-delete", api.Middleware(http.HandlerFunc(civ.BulkDeleteCommunityCiviliansHandler))).Methods("POST")
	apiV2.Handle("/community/{communityId}/members", api.Middleware(http.HandlerFunc(c.FetchCommunityMembersHandlerV2))).Methods("GET")
	apiV2.Handle("/community/{communityId}/member-status-counts", api.Middleware(http.HandlerFunc(c.MemberStatusCountsHandler))).Methods("GET")
	apiV2.Handle("/community/{communityId}/units", api.Middleware(http.HandlerFunc(c.FetchCommunityUnitsHandlerV2))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/roles", api.Middleware(http.HandlerFunc(c.GetRolesByCommunityIDHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/roles", api.Middleware(http.HandlerFunc(c.AddRoleToCommunityHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/roles/reorder", api.Middleware(http.HandlerFunc(c.ReorderRolesHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/fines", api.Middleware(http.HandlerFunc(c.SetCommunityFinesHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/penal-codes", api.Middleware(http.HandlerFunc(c.GetCommunityPenalCodesHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/penal-codes", api.Middleware(http.HandlerFunc(c.SetCommunityPenalCodesHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/penal-codes/reset", api.Middleware(http.HandlerFunc(c.ResetCommunityPenalCodesHandler))).Methods("POST")
	apiCreate.Handle("/community/{community_id}/archive", api.Middleware(http.HandlerFunc(c.ArchiveCommunityHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/roles/{roleId}/members", api.Middleware(http.HandlerFunc(c.FetchCommunityMembersByRoleIDHandler))).Methods("GET")
	apiV2.Handle("/community/{communityId}/roles/{roleId}/members", api.Middleware(http.HandlerFunc(c.FetchCommunityMembersByRoleIDHandlerV2))).Methods("GET")
	apiV2.Handle("/community/{communityId}/roles/{roleId}/members/exclude", api.Middleware(http.HandlerFunc(c.FetchCommunityMembersExcludeRoleHandlerV2))).Methods("GET")
	apiV2.Handle("/community/{communityId}/transfer-ownership", api.Middleware(http.HandlerFunc(c.TransferCommunityOwnershipHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/roles/{roleId}/members", api.Middleware(http.HandlerFunc(c.UpdateRoleMembersHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/roles/{roleId}/name", api.Middleware(http.HandlerFunc(c.UpdateRoleNameHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/roles/{roleId}/permissions", api.Middleware(http.HandlerFunc(c.UpdateRolePermissionsHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/roles/{roleId}/members/{memberId}", api.Middleware(http.HandlerFunc(c.DeleteRoleMemberHandler))).Methods("DELETE")
	apiCreate.Handle("/community/{communityId}/roles/{roleId}", api.Middleware(http.HandlerFunc(c.DeleteRoleByIDHandler))).Methods("DELETE")
	apiCreate.Handle("/community/{communityId}/banned-users", api.Middleware(http.HandlerFunc(c.GetBannedUsersHandler))).Methods("GET")
	apiV2.Handle("/community/{communityId}/banned-users", api.Middleware(http.HandlerFunc(c.FetchBannedUsersHandlerV2))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/online-users", api.Middleware(http.HandlerFunc(c.GetOnlineUsersHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/add-invite-code", api.Middleware(http.HandlerFunc(c.AddInviteCodeHandler))).Methods("POST")
	apiV2.Handle("/community/{communityId}/invite-codes", api.Middleware(http.HandlerFunc(c.GetCommunityInviteCodesHandlerV2))).Methods("GET")
	apiV2.Handle("/community/{communityId}/civilians", api.Middleware(http.HandlerFunc(c.GetCommunityCiviliansHandlerV2))).Methods("GET")
	apiV2.Handle("/community/{communityId}/vehicles", api.Middleware(http.HandlerFunc(c.GetCommunityVehiclesHandlerV2))).Methods("GET")
	apiV2.Handle("/community/{communityId}/firearms", api.Middleware(http.HandlerFunc(c.GetCommunityFirearmsHandlerV2))).Methods("GET")
	apiV2.Handle("/community/{communityId}/audit-logs", api.Middleware(http.HandlerFunc(c.GetCommunityAuditLogsHandler))).Methods("GET")
	apiV2.Handle("/community/{communityId}/rp-promotion", api.Middleware(http.HandlerFunc(c.GetRpPromotionHandler))).Methods("GET")
	apiV2.Handle("/community/{communityId}/rp-promotion", api.Middleware(http.HandlerFunc(c.PostRpPromotionHandler))).Methods("POST")
	apiCreate.Handle("/invite-code/{inviteCodeId}", api.Middleware(http.HandlerFunc(c.DeleteInviteCodeHandler))).Methods("DELETE")
	apiCreate.Handle("/community/{communityId}/invite-codes/expired", api.Middleware(http.HandlerFunc(c.DeleteExpiredInviteCodesHandler))).Methods("DELETE")
	apiV2.Handle("/community/{communityId}/my-departments", api.Middleware(http.HandlerFunc(c.GetUserMemberDepartmentsHandler))).Methods("GET")
	apiV2.Handle("/community/{communityId}/your-departments", api.Middleware(http.HandlerFunc(c.GetPaginatedAllDepartmentsHandler))).Methods("GET")
	apiV2.Handle("/community/{communityId}/departments/non-member", api.Middleware(http.HandlerFunc(c.GetNonMemberDepartmentsHandler))).Methods("GET")
	apiV2.Handle("/community/{communityId}/all-departments", api.Middleware(http.HandlerFunc(c.GetPaginatedAllDepartmentsHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments", api.Middleware(http.HandlerFunc(c.FetchAllCommunityDepartmentsHandler))).Methods("GET")
	apiV2.Handle("/community/{communityId}/departments", api.Middleware(http.HandlerFunc(c.GetPaginatedDepartmentsHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments", api.Middleware(http.HandlerFunc(c.CreateCommunityDepartmentHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}", api.Middleware(http.HandlerFunc(c.FetchDepartmentByIDHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}", api.Middleware(http.HandlerFunc(c.DeleteCommunityDepartmentByIDHandler))).Methods("DELETE")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}", api.Middleware(http.HandlerFunc(c.UpdateDepartmentDetailsHandler))).Methods("PATCH")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/components", api.Middleware(http.HandlerFunc(c.UpdateDepartmentComponentsHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/user/{userId}/departments", api.Middleware(http.HandlerFunc(c.FetchUserDepartmentsHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/members", api.Middleware(http.HandlerFunc(c.GetDepartmentMembersHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/members", api.Middleware(http.HandlerFunc(c.UpdateDepartmentMembersHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/remove-user", api.Middleware(http.HandlerFunc(c.RemoveUserFromDepartmentHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/update-image", api.Middleware(http.HandlerFunc(c.UpdateDepartmentImageLinkHandler))).Methods("PATCH")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/join-requests", api.Middleware(http.HandlerFunc(c.UpdateDepartmentJoinRequestHandler))).Methods("PUT")

	// Department Rank routes
	apiCreate.Handle("/community/{communityId}/pending-promotion-counts", api.Middleware(http.HandlerFunc(c.GetPendingPromotionCountsHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/ranks", api.Middleware(http.HandlerFunc(c.GetRanksHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/ranks", api.Middleware(http.HandlerFunc(c.CreateRankHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/ranks/reorder", api.Middleware(http.HandlerFunc(c.ReorderRanksHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/ranks/check-promotions", api.Middleware(http.HandlerFunc(c.CheckAllPromotionsHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/pending-promotions", api.Middleware(http.HandlerFunc(c.GetPendingPromotionsHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/ranks/{rankId}", api.Middleware(http.HandlerFunc(c.UpdateRankHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/ranks/{rankId}", api.Middleware(http.HandlerFunc(c.DeleteRankHandler))).Methods("DELETE")
	apiCreate.Handle("/community/{communityId}/ranks/metric-types", api.Middleware(http.HandlerFunc(c.GetMetricTypesHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/ranks/metric-types", api.Middleware(http.HandlerFunc(c.GetDepartmentMetricTypesHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/members/{userId}/stats", api.Middleware(http.HandlerFunc(c.GetOfficerStatsHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/members/{userId}/rank-progress", api.Middleware(http.HandlerFunc(c.GetRankProgressHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/members/{userId}/rank", api.Middleware(http.HandlerFunc(c.AssignMemberRankHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/members/{userId}/custom-requirements/{requirementId}", api.Middleware(http.HandlerFunc(c.ToggleCustomRequirementHandler))).Methods("PUT")

	apiCreate.Handle("/community/{communityId}/tenCodes/active", api.Middleware(http.HandlerFunc(c.GetActiveTenCodeHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/tenCodes/bulk", api.Middleware(http.HandlerFunc(c.BulkReplaceTenCodesHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/tenCodes/reset", api.Middleware(http.HandlerFunc(c.ResetTenCodesHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/tenCodes/{codeId}", api.Middleware(http.HandlerFunc(c.UpdateTenCodeHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/tenCodes/{codeId}", api.Middleware(http.HandlerFunc(c.DeleteTenCodeHandler))).Methods("DELETE")
	apiCreate.Handle("/community/{communityId}/tenCodes", api.Middleware(http.HandlerFunc(c.AddTenCodeHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/members/tenCode/bulk", api.Middleware(http.HandlerFunc(c.BulkSetMemberTenCodeHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/members/{userId}/tenCode", api.Middleware(http.HandlerFunc(c.SetMemberTenCodeHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/members/{userId}/department-callsigns", api.Middleware(http.HandlerFunc(c.GetDepartmentCallSignsHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/members/{userId}/department-callsigns", api.Middleware(http.HandlerFunc(c.SetDepartmentCallSignHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/events", api.Middleware(http.HandlerFunc(c.GetEventsByCommunityIDHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/events", api.Middleware(http.HandlerFunc(c.AddEventToCommunityHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/events/{eventId}", api.Middleware(http.HandlerFunc(c.GetEventByIDHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/events/{eventId}", api.Middleware(http.HandlerFunc(c.UpdateEventByIDHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/events/{eventId}", api.Middleware(http.HandlerFunc(c.DeleteEventByIDHandler))).Methods("DELETE")

	// Announcement routes
	apiCreate.Handle("/community/{communityId}/announcements", http.HandlerFunc(announcement.GetAnnouncementsHandler)).Methods("GET")
	apiCreate.Handle("/community/{communityId}/announcements", http.HandlerFunc(announcement.CreateAnnouncementHandler)).Methods("POST")
	apiCreate.Handle("/announcement/{announcementId}", http.HandlerFunc(announcement.GetAnnouncementHandler)).Methods("GET")
	apiCreate.Handle("/announcement/{announcementId}", http.HandlerFunc(announcement.UpdateAnnouncementHandler)).Methods("PUT")
	apiCreate.Handle("/announcement/{announcementId}", http.HandlerFunc(announcement.DeleteAnnouncementHandler)).Methods("DELETE")
	apiCreate.Handle("/announcement/{announcementId}/reactions", http.HandlerFunc(announcement.AddReactionHandler)).Methods("POST")
	apiCreate.Handle("/announcement/{announcementId}/reactions", http.HandlerFunc(announcement.RemoveReactionHandler)).Methods("DELETE")
	apiCreate.Handle("/announcement/{announcementId}/comments", http.HandlerFunc(announcement.AddCommentHandler)).Methods("POST")
	apiCreate.Handle("/announcement/{announcementId}/comments/{commentId}", http.HandlerFunc(announcement.UpdateCommentHandler)).Methods("PUT")
	apiCreate.Handle("/announcement/{announcementId}/comments/{commentId}", http.HandlerFunc(announcement.DeleteCommentHandler)).Methods("DELETE")
	apiCreate.Handle("/announcement/{announcementId}/read", http.HandlerFunc(announcement.MarkAsReadHandler)).Methods("POST")

	// Panic Alert routes (must come before generic {community_id}/{owner_id} route)
	apiCreate.Handle("/community/{communityId}/panic-alerts", api.Middleware(http.HandlerFunc(c.CreatePanicAlertHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/panic-alerts", api.Middleware(http.HandlerFunc(c.GetPanicAlertsHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/panic-alerts/{alertId}", api.Middleware(http.HandlerFunc(c.ClearPanicAlertHandler))).Methods("DELETE")
	apiCreate.Handle("/community/{communityId}/panic-alerts/user/{userId}", api.Middleware(http.HandlerFunc(c.ClearUserPanicAlertsHandler))).Methods("DELETE")
	apiCreate.Handle("/community/{communityId}/panic-alerts/test-socket", api.Middleware(http.HandlerFunc(c.TestPanicSocketHandler))).Methods("POST")

	// Signal 100 routes
	apiCreate.Handle("/community/{communityId}/signal-100", api.Middleware(http.HandlerFunc(c.GetSignal100Handler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/signal-100", api.Middleware(http.HandlerFunc(c.ActivateSignal100Handler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/signal-100", api.Middleware(http.HandlerFunc(c.ClearSignal100Handler))).Methods("DELETE")

	// Tone Board routes
	apiCreate.Handle("/community/{communityId}/tones", api.Middleware(http.HandlerFunc(c.SendToneHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/tones", api.Middleware(http.HandlerFunc(c.GetToneLogHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/tone-groups", api.Middleware(http.HandlerFunc(c.GetToneGroupsHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/tone-groups", api.Middleware(http.HandlerFunc(c.CreateToneGroupHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/tone-groups/{groupId}", api.Middleware(http.HandlerFunc(c.DeleteToneGroupHandler))).Methods("DELETE")

	// Tone Sounds routes (custom uploaded tones)
	apiCreate.Handle("/community/{communityId}/tone-sounds", api.Middleware(http.HandlerFunc(c.GetToneSoundsHandler))).Methods("GET")
	apiCreate.Handle("/community/{communityId}/tone-sounds", api.Middleware(http.HandlerFunc(c.CreateToneSoundHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/tone-sounds/{soundKey}", api.Middleware(http.HandlerFunc(c.UpdateToneSoundHandler))).Methods("PATCH")
	apiCreate.Handle("/community/{communityId}/tone-sounds/{soundKey}", api.Middleware(http.HandlerFunc(c.DeleteToneSoundHandler))).Methods("DELETE")
	apiCreate.Handle("/community/{communityId}/tone-defaults", api.Middleware(http.HandlerFunc(c.SetToneDefaultHandler))).Methods("PUT")

	apiCreate.Handle("/community/{community_id}/{owner_id}", api.Middleware(http.HandlerFunc(c.CommunityByCommunityAndOwnerIDHandler))).Methods("GET")
	apiCreate.Handle("/communities/leaderboard", http.HandlerFunc(c.CommunityLeaderboardHandler)).Methods("GET")
	apiV2.Handle("/communities/leaderboard", http.HandlerFunc(c.CommunityLeaderboardHandler)).Methods("GET")
	apiCreate.Handle("/communities/elite", api.Middleware(http.HandlerFunc(c.GetEliteCommunitiesHandler))).Methods("GET")
	apiV2.Handle("/communities/elite", api.Middleware(http.HandlerFunc(c.FetchEliteCommunitiesHandler))).Methods("GET")
	// Registered before any single-segment wildcard on this router so the literal
	// path always wins the match.
	apiV2.Handle("/communities/recommended", api.Middleware(http.HandlerFunc(c.FetchRecommendedCommunitiesHandler))).Methods("GET")
	apiCreate.Handle("/communities/{owner_id}", api.Middleware(http.HandlerFunc(c.CommunitiesByOwnerIDHandler))).Methods("GET")
	apiV2.Handle("/communities/{owner_id}", api.Middleware(http.HandlerFunc(c.CommunitiesByOwnerIDHandlerV2))).Methods("GET")
	apiCreate.Handle("/communities/tag/{tag}", api.Middleware(http.HandlerFunc(c.FetchCommunitiesByTagHandler))).Methods("GET")
	apiV2.Handle("/communities/tag/{tag}", api.Middleware(http.HandlerFunc(c.FetchCommunitiesByTagHandlerV2))).Methods("GET")

	apiV2.Handle("/departments-screen-data", api.Middleware(http.HandlerFunc(dept.GetDepartmentsScreenDataHandler))).Methods("GET")

	apiCreate.Handle("/user/create-user", http.HandlerFunc(u.UserCreateHandler)).Methods("POST")
	apiCreate.Handle("/user/check-user", http.HandlerFunc(u.UserCheckEmailHandler)).Methods("POST")
	apiCreate.Handle("/user/reset-password", http.HandlerFunc(u.UserResetPasswordHandler)).Methods("POST")
	apiCreate.Handle("/user/sync-password", http.HandlerFunc(u.SyncPasswordHandler)).Methods("POST")
	apiCreate.Handle("/user/online-status", api.Middleware(http.HandlerFunc(u.SetOnlineStatusHandler))).Methods("PUT")
	apiCreate.Handle("/user/push-token", api.Middleware(http.HandlerFunc(u.RegisterPushTokenHandler))).Methods("POST")
	apiCreate.Handle("/user/push-token", api.Middleware(http.HandlerFunc(u.RemovePushTokenHandler))).Methods("DELETE")
	apiCreate.Handle("/user/block", api.Middleware(http.HandlerFunc(u.BlockUserHandler))).Methods("POST")
	apiCreate.Handle("/user/unblock", api.Middleware(http.HandlerFunc(u.UnblockUserHandler))).Methods("POST")
	apiCreate.Handle("/user/unfriend", api.Middleware(http.HandlerFunc(u.UnfriendUserHandler))).Methods("POST")
	apiCreate.Handle("/user/last-accessed-community", api.Middleware(http.HandlerFunc(u.UpdateLastAccessedCommunityHandler))).Methods("PUT")
	apiCreate.Handle("/user/subscribe", api.Middleware(http.HandlerFunc(u.SubscribeUserHandler))).Methods("POST")
	apiCreate.Handle("/user/create-checkout-session", api.Middleware(http.HandlerFunc(u.CreateCheckoutSessionHandler))).Methods("POST")
	apiCreate.Handle("/user/verify-subscription", api.Middleware(http.HandlerFunc(u.VerifySubscriptionHandler))).Methods("POST")
	apiCreate.Handle("/user/cancel-subscription", api.Middleware(http.HandlerFunc(u.CancelSubscriptionHandler))).Methods("POST")
	apiCreate.Handle("/user/unsubscribe", api.Middleware(http.HandlerFunc(u.UnsubscribeUserHandler))).Methods("POST")
	apiCreate.Handle("/user/{userId}/add-friend", api.Middleware(http.HandlerFunc(u.AddFriendHandler))).Methods("POST")
	apiCreate.Handle("/user/{user_id}/subscription", api.Middleware(http.HandlerFunc(u.UpdateUserSubscriptionHandler))).Methods("PUT")
	apiCreate.Handle("/user/{user_id}/update-status", api.Middleware(http.HandlerFunc(u.UpdateFriendStatusHandler))).Methods("PUT")
	apiCreate.Handle("/user/{userId}/communities", api.Middleware(http.HandlerFunc(u.GetUserCommunitiesHandler))).Methods("GET")
	// Active civilian per (user, community) — shared with the Discord bot.
	apiV2.Handle("/user/active-civilian", api.Middleware(http.HandlerFunc(u.GetActiveCivilianHandler))).Methods("GET")
	apiV2.Handle("/user/active-civilian", api.Middleware(http.HandlerFunc(u.SetActiveCivilianHandler))).Methods("PUT")
	apiV2.Handle("/user/{userId}/communities", api.Middleware(http.HandlerFunc(u.FetchUserCommunitiesHandler))).Methods("GET")
	apiV2.Handle("/user/{userId}/boost-communities", api.Middleware(http.HandlerFunc(u.BoostCommunitiesHandler))).Methods("GET")
	apiCreate.Handle("/user/{userId}/communities", api.Middleware(http.HandlerFunc(u.AddCommunityToUserHandler))).Methods("PUT")
	apiCreate.Handle("/user/{userId}/random-communities", api.Middleware(http.HandlerFunc(u.GetRandomCommunitiesHandler))).Methods("GET")
	apiCreate.Handle("/user/{userId}/prioritized-communities", api.Middleware(http.HandlerFunc(u.GetPrioritizedCommunitiesHandler))).Methods("GET")
	apiV2.Handle("/user/{userId}/prioritized-communities", api.Middleware(http.HandlerFunc(u.FetchPrioritizedCommunitiesHandler))).Methods("GET")
	apiCreate.Handle("/user/{userId}/dismiss-tutorial", api.Middleware(http.HandlerFunc(u.DismissTutorialHandler))).Methods("PUT")
	apiCreate.Handle("/user/{userId}/alert-sounds-enabled", api.Middleware(http.HandlerFunc(u.SetAlertSoundsEnabledHandler))).Methods("PUT")
	apiCreate.Handle("/user/{userId}/quick-action-usage", api.Middleware(http.HandlerFunc(u.RecordQuickActionUsageHandler))).Methods("POST")
	// Platform-wide launch countdowns (website, mobile, Discord bot).
	apiCreate.Handle("/countdowns", api.Middleware(http.HandlerFunc(countdown.ListCountdownsHandler))).Methods("GET")

	// Internal promotions, shown by the clients in an ad slot that did not fill.
	apiCreate.Handle("/house-promos", api.Middleware(http.HandlerFunc(housePromo.ListHousePromosHandler))).Methods("GET")
	apiCreate.Handle("/user/{userId}/announcements", api.Middleware(http.HandlerFunc(changelog.GetUserAnnouncementsHandler))).Methods("GET")
	apiCreate.Handle("/user/{userId}/mark-announcement-seen", api.Middleware(http.HandlerFunc(changelog.MarkAnnouncementSeenHandler))).Methods("PUT")
	apiCreate.Handle("/user/{userId}/remove-community", api.Middleware(http.HandlerFunc(u.RemoveCommunityFromUserHandler))).Methods("DELETE")
	apiCreate.Handle("/user/{userId}/ban-community", api.Middleware(http.HandlerFunc(u.BanUserFromCommunityHandler))).Methods("POST")
	apiCreate.Handle("/user/{userId}/unban-community", api.Middleware(http.HandlerFunc(u.UnbanUserFromCommunityHandler))).Methods("POST")
	apiCreate.Handle("/users/{userId}/notes", api.Middleware(http.HandlerFunc(u.AddUserNoteHandler))).Methods("POST")
	apiCreate.Handle("/users/{userId}/notes/{noteId}", api.Middleware(http.HandlerFunc(u.UpdateUserNoteHandler))).Methods("PUT")
	apiCreate.Handle("/users/{userId}/notes/{noteId}", api.Middleware(http.HandlerFunc(u.DeleteUserNoteHandler))).Methods("DELETE")
	apiCreate.Handle("/user/{userId}/pending-community-request", api.Middleware(http.HandlerFunc(u.PendingCommunityRequestHandler))).Methods("POST")
	apiCreate.Handle("/user/{userId}/pending-community-request", api.Middleware(http.HandlerFunc(u.CancelPendingCommunityRequestHandler))).Methods("DELETE")
	apiCreate.Handle("/user/{userId}/pending-department-request", api.Middleware(http.HandlerFunc(u.AddUserToPendingDepartmentHandler))).Methods("POST")
	apiCreate.Handle("/user/{userId}/pending-department-request", api.Middleware(http.HandlerFunc(u.CancelPendingDepartmentRequestHandler))).Methods("DELETE")
	apiCreate.Handle("/user/{user_id}/deactivate", api.Middleware(http.HandlerFunc(u.DeactivateUserHandler))).Methods("DELETE")
	apiCreate.Handle("/user/{user_id}/notifications/read-all", api.Middleware(http.HandlerFunc(u.MarkAllNotificationsAsReadHandler))).Methods("PUT")
	apiCreate.Handle("/user/{user_id}/notifications/{notification_id}/read", api.Middleware(http.HandlerFunc(u.MarkNotificationAsReadHandler))).Methods("PUT")
	apiCreate.Handle("/user/{user_id}/notifications/{notification_id}", api.Middleware(http.HandlerFunc(u.DeleteNotificationHandler))).Methods("DELETE")
	// Legacy v1 email change (password-only). Retained for backward compatibility while
	// clients migrate to the verified v2 flow below — plan to delete after migration.
	apiCreate.Handle("/user/{user_id}/email", api.Middleware(http.HandlerFunc(u.ChangeEmailHandler))).Methods("PUT")
	// Verified v2 email + password change. Step 1 mails a 6-digit code to the user's CURRENT
	// address; step 2 submits the code and applies the change. See accountchange.go.
	apiV2.Handle("/user/{user_id}/email/request-change", api.Middleware(http.HandlerFunc(pv.RequestEmailChangeHandler))).Methods("POST")
	apiV2.Handle("/user/{user_id}/email", api.Middleware(http.HandlerFunc(pv.ConfirmEmailChangeHandler))).Methods("PUT")
	apiV2.Handle("/user/{user_id}/password/request-change", api.Middleware(http.HandlerFunc(pv.RequestPasswordChangeHandler))).Methods("POST")
	apiV2.Handle("/user/{user_id}/password", api.Middleware(http.HandlerFunc(pv.ConfirmPasswordChangeHandler))).Methods("PUT")
	apiCreate.Handle("/user/{user_id}", api.Middleware(http.HandlerFunc(u.UpdateUserByIDHandler))).Methods("PUT")
	apiCreate.Handle("/user/{user_id}", api.Middleware(http.HandlerFunc(u.UserHandler))).Methods("GET")
	apiCreate.Handle("/users/discover-people", api.Middleware(http.HandlerFunc(u.UsersDiscoverPeopleHandler))).Methods("GET")
	apiCreate.Handle("/users/last-accessed-community", api.Middleware(http.HandlerFunc(u.UsersLastAccessedCommunityHandler))).Methods("GET")
	apiCreate.Handle("/users/friends", api.Middleware(http.HandlerFunc(u.UserFriendsHandler))).Methods("GET")
	apiCreate.Handle("/users/notifications", api.Middleware(http.HandlerFunc(u.AddNotificationHandler))).Methods("POST")
	apiV2.Handle("/users/{user_id}/notifications", api.Middleware(http.HandlerFunc(u.GetUserNotificationsHandlerV2))).Methods("GET")
	apiCreate.Handle("/users/{user_id}/notifications", api.Middleware(http.HandlerFunc(u.GetUserNotificationsHandler))).Methods("GET")
	apiCreate.Handle("/users/{userId}/friends", api.Middleware(http.HandlerFunc(u.fetchUserFriendsByID))).Methods("GET")
	apiCreate.Handle("/users/{friend_id}/friends-and-mutual-friends", api.Middleware(http.HandlerFunc(u.fetchFriendsAndMutualFriendsCount))).Methods("GET")
	apiCreate.Handle("/users/{active_community_id}", api.Middleware(http.HandlerFunc(u.UsersFindAllHandler))).Methods("GET")
	apiCreate.Handle("/users", api.Middleware(http.HandlerFunc(u.FetchUsersByIdsHandler))).Methods("POST")
	// All routes for user must go above this line

	// User Preferences routes
	apiCreate.Handle("/user-preferences/{user_id}", api.Middleware(http.HandlerFunc(userPrefs.GetUserPreferencesHandler))).Methods("GET")
	apiCreate.Handle("/user-preferences", api.Middleware(http.HandlerFunc(userPrefs.CreateUserPreferencesHandler))).Methods("POST")
	apiCreate.Handle("/user-preferences/{user_id}", api.Middleware(http.HandlerFunc(userPrefs.UpdateUserPreferencesHandler))).Methods("PUT")
	apiCreate.Handle("/user-preferences/{user_id}", api.Middleware(http.HandlerFunc(userPrefs.DeleteUserPreferencesHandler))).Methods("DELETE")
	apiCreate.Handle("/user-preferences/{user_id}/community/{community_id}/department-order", api.Middleware(http.HandlerFunc(userPrefs.GetDepartmentOrderHandler))).Methods("GET")
	apiCreate.Handle("/user-preferences/{user_id}/community/{community_id}/department-order", api.Middleware(http.HandlerFunc(userPrefs.UpdateDepartmentOrderHandler))).Methods("PUT")
	apiCreate.Handle("/user/{user_id}/notification-preferences", api.Middleware(http.HandlerFunc(userPrefs.GetNotificationPreferencesHandler))).Methods("GET")
	apiCreate.Handle("/user/{user_id}/notification-preferences", api.Middleware(http.HandlerFunc(userPrefs.UpdateNotificationPreferencesHandler))).Methods("PUT")
	apiCreate.Handle("/admin/beta-dashboard-metrics", http.HandlerFunc(userPrefs.GetBetaDashboardMetricsHandler)).Methods("GET")
	apiCreate.Handle("/admin/beta-dashboard-metrics/daily", http.HandlerFunc(userPrefs.GetBetaDashboardMetricsDailyHandler)).Methods("GET")
	apiCreate.Handle("/beta-feedback", http.HandlerFunc(betaFeedback.CreateBetaFeedbackHandler)).Methods("POST")
	apiCreate.Handle("/admin/changelog", http.HandlerFunc(changelog.CreateChangelogPostHandler)).Methods("POST")
	apiCreate.Handle("/admin/changelog", http.HandlerFunc(changelog.ListChangelogPostsHandler)).Methods("GET")
	apiCreate.Handle("/admin/beta-feedback", http.HandlerFunc(betaFeedback.ListBetaFeedbackHandler)).Methods("GET")
	apiCreate.Handle("/admin/beta-feedback/{id}", http.HandlerFunc(betaFeedback.ResolveBetaFeedbackHandler)).Methods("PATCH")
	apiCreate.Handle("/admin/beta-feedback/{id}", http.HandlerFunc(betaFeedback.DeleteBetaFeedbackHandler)).Methods("DELETE")

	// Civilian approval routes (must come before parameterized routes)
	apiCreate.Handle("/civilian/approval", api.Middleware(http.HandlerFunc(civ.CivilianApprovalHandler))).Methods("POST")
	apiCreate.Handle("/civilian/admin-approval", api.Middleware(http.HandlerFunc(civ.AdminCivilianApprovalHandler))).Methods("POST")
	apiCreate.Handle("/civilian/pending-approvals", api.Middleware(http.HandlerFunc(civ.PendingApprovalsHandler))).Methods("GET")

	// Civilian parameterized routes
	apiCreate.Handle("/civilian/{civilian_id}", api.Middleware(http.HandlerFunc(civ.CivilianByIDHandler))).Methods("GET")
	apiCreate.Handle("/civilian/{civilian_id}", api.Middleware(http.HandlerFunc(civ.UpdateCivilianHandler))).Methods("PUT")
	apiCreate.Handle("/civilian/{civilian_id}", api.Middleware(http.HandlerFunc(civ.DeleteCivilianHandler))).Methods("DELETE")
	apiCreate.Handle("/civilian/{civilian_id}/criminal-history", api.Middleware(http.HandlerFunc(civ.AddCriminalHistoryHandler))).Methods("POST")
	apiCreate.Handle("/civilian/{civilian_id}/criminal-history/{citation_id}", api.Middleware(http.HandlerFunc(civ.UpdateCriminalHistoryHandler))).Methods("PUT")
	apiCreate.Handle("/civilian/{civilian_id}/criminal-history/{citation_id}", api.Middleware(http.HandlerFunc(civ.DeleteCriminalHistoryHandler))).Methods("DELETE")
	apiCreate.Handle("/civilian", api.Middleware(http.HandlerFunc(civ.CreateCivilianHandler))).Methods("POST")
	apiCreate.Handle("/civilians", api.Middleware(http.HandlerFunc(civ.CivilianHandler))).Methods("GET")
	apiCreate.Handle("/civilians/user/{user_id}", api.Middleware(http.HandlerFunc(civ.CiviliansByUserIDHandler))).Methods("GET")
	apiCreate.Handle("/civilians/search", api.Middleware(http.HandlerFunc(civ.CiviliansByNameSearchHandler))).Methods("GET")
	apiV2.Handle("/civilians/search", api.Middleware(http.HandlerFunc(civ.CiviliansSearchHandlerV2))).Methods("POST")
	apiV2.Handle("/civilians/user/{user_id}", api.Middleware(http.HandlerFunc(civ.CiviliansByUserIDHandlerV2))).Methods("GET")
	apiV2.Handle("/vehicles/user/{user_id}", api.Middleware(http.HandlerFunc(v.VehiclesByUserIDHandlerV2))).Methods("GET")
	apiV2.Handle("/firearms/user/{user_id}", api.Middleware(http.HandlerFunc(f.FirearmsByUserIDHandlerV2))).Methods("GET")

	apiCreate.Handle("/vehicle/{vehicle_id}", api.Middleware(http.HandlerFunc(v.VehicleByIDHandler))).Methods("GET")
	apiCreate.Handle("/vehicle/{vehicle_id}", api.Middleware(http.HandlerFunc(v.UpdateVehicleHandler))).Methods("PUT")
	apiCreate.Handle("/vehicle/{vehicle_id}", api.Middleware(http.HandlerFunc(v.DeleteVehicleHandler))).Methods("DELETE")
	apiCreate.Handle("/vehicle", api.Middleware(http.HandlerFunc(v.CreateVehicleHandler))).Methods("POST")
	apiCreate.Handle("/vehicles", api.Middleware(http.HandlerFunc(v.VehicleHandler))).Methods("GET")
	apiCreate.Handle("/vehicles/user/{user_id}", api.Middleware(http.HandlerFunc(v.VehiclesByUserIDHandler))).Methods("GET")
	apiCreate.Handle("/vehicles/registered-owner/{registered_owner_id}", api.Middleware(http.HandlerFunc(v.VehiclesByRegisteredOwnerIDHandler))).Methods("GET")
	apiCreate.Handle("/vehicles/search", api.Middleware(http.HandlerFunc(v.VehicleSearchHandler))).Methods("GET")

	apiCreate.Handle("/firearm/{firearm_id}", api.Middleware(http.HandlerFunc(f.FirearmByIDHandler))).Methods("GET")
	apiCreate.Handle("/firearm/{firearm_id}", api.Middleware(http.HandlerFunc(f.UpdateFirearmHandler))).Methods("PUT")
	apiCreate.Handle("/firearm/{firearm_id}", api.Middleware(http.HandlerFunc(f.DeleteFirearmHandler))).Methods("DELETE")
	apiCreate.Handle("/firearm", api.Middleware(http.HandlerFunc(f.CreateFirearmHandler))).Methods("POST")
	apiCreate.Handle("/firearms", api.Middleware(http.HandlerFunc(f.FirearmHandler))).Methods("GET")
	apiCreate.Handle("/firearms/user/{user_id}", api.Middleware(http.HandlerFunc(f.FirearmsByUserIDHandler))).Methods("GET")
	apiCreate.Handle("/firearms/registered-owner/{registered_owner_id}", api.Middleware(http.HandlerFunc(f.FirearmsByRegisteredOwnerIDHandler))).Methods("GET")
	apiCreate.Handle("/firearms/search", api.Middleware(http.HandlerFunc(f.FirearmsSearchHandler))).Methods("GET")

	apiCreate.Handle("/license/{license_id}", api.Middleware(http.HandlerFunc(l.LicenseByIDHandler))).Methods("GET")
	apiCreate.Handle("/license/{license_id}", api.Middleware(http.HandlerFunc(l.UpdateLicenseByIDHandler))).Methods("PUT")
	apiCreate.Handle("/license/{license_id}", api.Middleware(http.HandlerFunc(l.DeleteLicenseByIDHandler))).Methods("DELETE")
	apiCreate.Handle("/license", api.Middleware(http.HandlerFunc(l.CreateLicenseHandler))).Methods("POST")
	apiCreate.Handle("/licenses/civilian/{civilian_id}", api.Middleware(http.HandlerFunc(l.LicensesByCivilianIDHandler))).Methods("GET")

	apiCreate.Handle("/warrant/{warrant_id}/review", api.Middleware(http.HandlerFunc(w.ReviewWarrantHandler))).Methods("PUT")
	apiCreate.Handle("/warrant/{warrant_id}/execute", api.Middleware(http.HandlerFunc(w.ExecuteWarrantHandler))).Methods("PUT")
	apiCreate.Handle("/warrant/{warrant_id}", api.Middleware(http.HandlerFunc(w.WarrantByIDHandler))).Methods("GET")
	apiCreate.Handle("/warrant/{warrant_id}", api.Middleware(http.HandlerFunc(w.UpdateWarrantHandler))).Methods("PUT")
	apiCreate.Handle("/warrant/{warrant_id}", api.Middleware(http.HandlerFunc(w.DeleteWarrantHandler))).Methods("DELETE")
	apiCreate.Handle("/warrant", api.Middleware(http.HandlerFunc(w.CreateWarrantHandler))).Methods("POST")
	apiCreate.Handle("/warrants", api.Middleware(http.HandlerFunc(w.WarrantHandler))).Methods("GET")
	apiCreate.Handle("/warrants/user/{user_id}", api.Middleware(http.HandlerFunc(w.WarrantsByUserIDHandler))).Methods("GET")
	apiCreate.Handle("/warrants/search", api.Middleware(http.HandlerFunc(w.WarrantsSearchHandler))).Methods("GET")
	apiCreate.Handle("/warrants/pending/community/{community_id}", api.Middleware(http.HandlerFunc(w.PendingWarrantsByCommunityHandler))).Methods("GET")
	apiV2.Handle("/warrants/community/{community_id}", api.Middleware(http.HandlerFunc(w.WarrantsByCommunityHandlerV2))).Methods("GET")

	// Configurable forms — templates
	apiCreate.Handle("/form-template", api.Middleware(http.HandlerFunc(formTemplate.CreateFormTemplateHandler))).Methods("POST")
	apiCreate.Handle("/form-template/{template_id}/versions", api.Middleware(http.HandlerFunc(formTemplate.FormTemplateVersionsHandler))).Methods("GET")
	apiCreate.Handle("/form-template/{template_id}", api.Middleware(http.HandlerFunc(formTemplate.FormTemplateByIDHandler))).Methods("GET")
	apiCreate.Handle("/form-template/{template_id}", api.Middleware(http.HandlerFunc(formTemplate.UpdateFormTemplateHandler))).Methods("PUT")
	apiCreate.Handle("/form-template/community/{community_id}/default/{slug}/hide", api.Middleware(http.HandlerFunc(formTemplate.HideDefaultFormTemplateHandler))).Methods("PUT")
	apiV2.Handle("/form-templates/community/{community_id}", api.Middleware(http.HandlerFunc(formTemplate.FormTemplatesByCommunityHandlerV2))).Methods("GET")
	apiV2.Handle("/form-templates/department/{dept_id}", api.Middleware(http.HandlerFunc(formTemplate.FormTemplatesByDepartmentHandlerV2))).Methods("GET")

	// Configurable forms — department toggles
	apiCreate.Handle("/department/{dept_id}/form-toggle/{slug}", api.Middleware(http.HandlerFunc(departmentFormToggle.SetDepartmentFormToggleHandler))).Methods("PUT")

	// Configurable forms — submissions
	apiCreate.Handle("/form-submission/draft", api.Middleware(http.HandlerFunc(formSubmission.FormSubmissionDraftHandler))).Methods("POST")
	apiCreate.Handle("/form-submission/{submission_id}", api.Middleware(http.HandlerFunc(formSubmission.FormSubmissionByIDHandler))).Methods("GET")
	apiCreate.Handle("/form-submission/{submission_id}", api.Middleware(http.HandlerFunc(formSubmission.UpdateFormSubmissionHandler))).Methods("PUT")
	apiCreate.Handle("/form-submission/{submission_id}", api.Middleware(http.HandlerFunc(formSubmission.DeleteFormSubmissionHandler))).Methods("DELETE")
	apiCreate.Handle("/form-submission", api.Middleware(http.HandlerFunc(formSubmission.CreateFormSubmissionHandler))).Methods("POST")
	apiV2.Handle("/form-submissions/community/{community_id}", api.Middleware(http.HandlerFunc(formSubmission.FormSubmissionsByCommunityHandlerV2))).Methods("GET")
	apiV2.Handle("/form-submissions/community/{community_id}/departments", api.Middleware(http.HandlerFunc(formSubmission.FormSubmissionsDepartmentsHandler))).Methods("GET")
	apiV2.Handle("/form-submissions/community/{community_id}/bulk-archive", api.Middleware(http.HandlerFunc(formSubmission.BulkArchiveFormSubmissionsHandler))).Methods("POST")
	apiV2.Handle("/form-submissions/community/{community_id}/purge", api.Middleware(http.HandlerFunc(formSubmission.PurgeFormSubmissionsHandler))).Methods("DELETE")
	apiV2.Handle("/form-submissions/by-link/{link_type}/{link_id}", api.Middleware(http.HandlerFunc(formSubmission.FormSubmissionsByLinkHandlerV2))).Methods("GET")
	apiV2.Handle("/form-templates/community/{community_id}/preview-rank-rule", api.Middleware(http.HandlerFunc(formTemplate.PreviewRankRuleHandler))).Methods("POST")

	// Court case routes
	apiV2.Handle("/court-cases/{case_id}/assign", api.Middleware(http.HandlerFunc(courtCaseHandler.AssignCourtCaseHandler))).Methods("PUT")
	apiV2.Handle("/court-cases/{case_id}/schedule", api.Middleware(http.HandlerFunc(courtCaseHandler.ScheduleCourtCaseHandler))).Methods("PUT")
	apiV2.Handle("/court-cases/{case_id}/resolve", api.Middleware(http.HandlerFunc(courtCaseHandler.ResolveCourtCaseHandler))).Methods("PUT")
	apiV2.Handle("/court-cases/{case_id}/resettle-inbox", api.Middleware(http.HandlerFunc(courtCaseHandler.ResettleInboxHandler))).Methods("POST")
	apiV2.Handle("/inbox/{id}/resettle", api.Middleware(http.HandlerFunc(courtCaseHandler.ResettleInboxByItemHandler))).Methods("POST")
	apiV2.Handle("/court-cases/{case_id}/status", api.Middleware(http.HandlerFunc(courtCaseHandler.UpdateCourtCaseStatusHandler))).Methods("PUT")
	apiV2.Handle("/court-cases/{case_id}", api.Middleware(http.HandlerFunc(courtCaseHandler.GetCourtCaseByIDHandler))).Methods("GET")
	apiV2.Handle("/court-cases/{case_id}", api.Middleware(http.HandlerFunc(courtCaseHandler.DeleteCourtCaseHandler))).Methods("DELETE")
	apiV2.Handle("/court-cases", api.Middleware(http.HandlerFunc(courtCaseHandler.CreateCourtCaseHandler))).Methods("POST")
	apiV2.Handle("/court-cases/search", api.Middleware(http.HandlerFunc(courtCaseHandler.SearchCourtCasesHandler))).Methods("POST")
	apiV2.Handle("/court-cases/community/{community_id}", api.Middleware(http.HandlerFunc(courtCaseHandler.GetCourtCasesByCommunityHandler))).Methods("GET")
	apiV2.Handle("/court-cases/civilian/{civilian_id}", api.Middleware(http.HandlerFunc(courtCaseHandler.GetCourtCasesByCivilianHandler))).Methods("GET")

	// Court session routes
	apiV2.Handle("/court-sessions/{session_id}/start", api.Middleware(http.HandlerFunc(courtSessionHandler.StartCourtSessionHandler))).Methods("PUT")
	apiV2.Handle("/court-sessions/{session_id}/end", api.Middleware(http.HandlerFunc(courtSessionHandler.EndCourtSessionHandler))).Methods("PUT")
	apiV2.Handle("/court-sessions/{session_id}/docket/{case_id}/activate", api.Middleware(http.HandlerFunc(courtSessionHandler.ActivateDocketEntryHandler))).Methods("PUT")
	apiV2.Handle("/court-sessions/{session_id}/join", api.Middleware(http.HandlerFunc(courtSessionHandler.JoinCourtSessionHandler))).Methods("POST")
	apiV2.Handle("/court-sessions/{session_id}/leave/{user_id}", api.Middleware(http.HandlerFunc(courtSessionHandler.LeaveCourtSessionHandler))).Methods("DELETE")
	apiV2.Handle("/court-sessions/{session_id}/chat", api.Middleware(http.HandlerFunc(courtSessionHandler.GetCourtChatHandler))).Methods("GET")
	apiV2.Handle("/court-sessions/{session_id}/chat", api.Middleware(http.HandlerFunc(courtSessionHandler.PostCourtChatHandler))).Methods("POST")
	apiV2.Handle("/court-sessions/{session_id}", api.Middleware(http.HandlerFunc(courtSessionHandler.GetCourtSessionByIDHandler))).Methods("GET")
	apiV2.Handle("/court-sessions/{session_id}", api.Middleware(http.HandlerFunc(courtSessionHandler.UpdateCourtSessionHandler))).Methods("PUT")
	apiV2.Handle("/court-sessions/{session_id}", api.Middleware(http.HandlerFunc(courtSessionHandler.DeleteCourtSessionHandler))).Methods("DELETE")
	apiV2.Handle("/court-sessions", api.Middleware(http.HandlerFunc(courtSessionHandler.CreateCourtSessionHandler))).Methods("POST")
	apiV2.Handle("/court-sessions/community/{community_id}", api.Middleware(http.HandlerFunc(courtSessionHandler.GetCourtSessionsByCommunityHandler))).Methods("GET")

	// EMS Medical Component routes (focused testing) - MUST come before generic /ems/{ems_id} route
	apiCreate.Handle("/ems/medical-component", api.Middleware(http.HandlerFunc(emsMedicalHandler.GetEMSMedicalComponentHandler))).Methods("GET")
	apiCreate.Handle("/ems/components", api.Middleware(http.HandlerFunc(emsMedicalHandler.GetEMSComponentsWithPaginationHandler))).Methods("GET")
	apiCreate.Handle("/ems/template-with-medical", api.Middleware(http.HandlerFunc(emsMedicalHandler.GetEMSTemplateWithMedicalComponentHandler))).Methods("GET")

	apiCreate.Handle("/ems/{ems_id}", api.Middleware(http.HandlerFunc(e.EmsByIDHandler))).Methods("GET")
	apiCreate.Handle("/ems", api.Middleware(http.HandlerFunc(e.EmsHandler))).Methods("GET")
	apiCreate.Handle("/ems/user/{user_id}", api.Middleware(http.HandlerFunc(e.EmsByUserIDHandler))).Methods("GET")
	// Old EMS vehicle routes (keeping for backward compatibility)
	// apiCreate.Handle("/emsVehicle/{ems_vehicle_id}", api.Middleware(http.HandlerFunc(ev.EmsVehicleByIDHandler))).Methods("GET")
	// apiCreate.Handle("/emsVehicles", api.Middleware(http.HandlerFunc(ev.EmsVehicleHandler))).Methods("GET")
	// apiCreate.Handle("/emsVehicles/user/{user_id}", api.Middleware(http.HandlerFunc(ev.EmsVehiclesByUserIDHandler))).Methods("GET")

	apiCreate.Handle("/call/{call_id}", api.Middleware(http.HandlerFunc(call.CallByIDHandler))).Methods("GET")
	apiCreate.Handle("/call/{call_id}", api.Middleware(http.HandlerFunc(call.UpdateCallByIDHandler))).Methods("PUT")
	apiCreate.Handle("/call/{call_id}", api.Middleware(http.HandlerFunc(call.DeleteCallByIDHandler))).Methods("DELETE")
	apiCreate.Handle("/call/{call_id}/note/{note_id}", api.Middleware(http.HandlerFunc(call.EditCallNoteByIDHandler))).Methods("PUT")
	apiCreate.Handle("/call/{call_id}/note/{note_id}", api.Middleware(http.HandlerFunc(call.DeleteCallNoteByIDHandler))).Methods("DELETE")
	apiCreate.Handle("/call/{call_id}/note", api.Middleware(http.HandlerFunc(call.AddCallNoteHandler))).Methods("POST")
	apiCreate.Handle("/calls", api.Middleware(http.HandlerFunc(call.CallHandler))).Methods("GET")
	apiCreate.Handle("/calls", api.Middleware(http.HandlerFunc(call.CreateCallHandler))).Methods("POST")
	apiCreate.Handle("/calls/community/{community_id}", api.Middleware(http.HandlerFunc(call.CallsByCommunityIDHandler))).Methods("GET") // Deprecated: use /api/v2/calls/community/{community_id}
	apiV2.Handle("/calls/community/{community_id}", api.Middleware(http.HandlerFunc(call.CallsByCommunityIDHandlerV2))).Methods("GET")   // v2 with pagination support

	apiCreate.Handle("/bolo/{bolo_id}", api.Middleware(http.HandlerFunc(bolo.GetBoloByIDHandler))).Methods("GET")
	apiCreate.Handle("/bolo/{bolo_id}", api.Middleware(http.HandlerFunc(bolo.UpdateBoloHandler))).Methods("PUT")
	apiCreate.Handle("/bolo/{bolo_id}", api.Middleware(http.HandlerFunc(bolo.DeleteBoloHandler))).Methods("DELETE")
	apiCreate.Handle("/bolo", api.Middleware(http.HandlerFunc(bolo.CreateBoloHandler))).Methods("POST")
	apiCreate.Handle("/bolos", api.Middleware(http.HandlerFunc(bolo.FetchDepartmentBolosHandler))).Methods("GET")

	// Most Wanted routes
	mostWanted := MostWanted{DB: databases.NewMostWantedDatabase(a.dbHelper), CivDB: databases.NewCivilianDatabase(a.dbHelper), ALDB: alDB, UDB: databases.NewUserDatabase(a.dbHelper)}
	apiV2.Handle("/community/{communityId}/most-wanted", api.Middleware(http.HandlerFunc(mostWanted.FetchMostWantedHandler))).Methods("GET")
	apiCreate.Handle("/most-wanted/reorder", api.Middleware(http.HandlerFunc(mostWanted.ReorderMostWantedHandler))).Methods("PUT")
	apiCreate.Handle("/most-wanted/{entry_id}", api.Middleware(http.HandlerFunc(mostWanted.GetMostWantedByIDHandler))).Methods("GET")
	apiCreate.Handle("/most-wanted", api.Middleware(http.HandlerFunc(mostWanted.CreateMostWantedHandler))).Methods("POST")
	apiCreate.Handle("/most-wanted/{entry_id}", api.Middleware(http.HandlerFunc(mostWanted.UpdateMostWantedHandler))).Methods("PUT")
	apiCreate.Handle("/most-wanted/{entry_id}", api.Middleware(http.HandlerFunc(mostWanted.DeleteMostWantedHandler))).Methods("DELETE")

	apiCreate.Handle("/arrest-report/{arrest_report_id}", api.Middleware(http.HandlerFunc(arrestReport.GetArrestReportByIDHandler))).Methods("GET")
	apiCreate.Handle("/arrest-report/{arrest_report_id}", api.Middleware(http.HandlerFunc(arrestReport.UpdateArrestReportHandler))).Methods("PUT")
	apiCreate.Handle("/arrest-report/{arrest_report_id}", api.Middleware(http.HandlerFunc(arrestReport.DeleteArrestReportHandler))).Methods("DELETE")
	apiCreate.Handle("/arrest-report", api.Middleware(http.HandlerFunc(arrestReport.CreateArrestReportHandler))).Methods("POST")
	apiCreate.Handle("/arrest-report/arrestee/{arrestee_id}", api.Middleware(http.HandlerFunc(arrestReport.GetArrestReportsByArresteeIDHandler))).Methods("GET")
	apiV2.Handle("/arrest-reports/community/{community_id}", api.Middleware(http.HandlerFunc(arrestReport.GetArrestReportsByCommunityHandler))).Methods("GET")

	// Medical Reports routes
	apiCreate.Handle("/medical-reports", api.Middleware(http.HandlerFunc(medicalReportHandler.GetMedicalReportsHandler))).Methods("GET")
	apiCreate.Handle("/medical-reports", api.Middleware(http.HandlerFunc(medicalReportHandler.CreateMedicalReportHandler))).Methods("POST")
	apiCreate.Handle("/medical-reports/{id}", api.Middleware(http.HandlerFunc(medicalReportHandler.GetMedicalReportByIDHandler))).Methods("GET")
	apiCreate.Handle("/medical-reports/{id}", api.Middleware(http.HandlerFunc(medicalReportHandler.UpdateMedicalReportHandler))).Methods("PUT")
	apiCreate.Handle("/medical-reports/{id}", api.Middleware(http.HandlerFunc(medicalReportHandler.DeleteMedicalReportHandler))).Methods("DELETE")

	// Medication routes
	apiCreate.Handle("/medications", api.Middleware(http.HandlerFunc(medicationHandler.GetMedicationsHandler))).Methods("GET")
	apiCreate.Handle("/medications", api.Middleware(http.HandlerFunc(medicationHandler.CreateMedicationHandler))).Methods("POST")
	apiCreate.Handle("/medications/{id}", api.Middleware(http.HandlerFunc(medicationHandler.GetMedicationByIDHandler))).Methods("GET")
	apiCreate.Handle("/medications/{id}", api.Middleware(http.HandlerFunc(medicationHandler.UpdateMedicationHandler))).Methods("PUT")
	apiCreate.Handle("/medications/{id}", api.Middleware(http.HandlerFunc(medicationHandler.DeleteMedicationHandler))).Methods("DELETE")

	// EMS Persona routes
	apiCreate.Handle("/ems-personas", api.Middleware(http.HandlerFunc(emsPersonaHandler.GetEMSPersonasHandler))).Methods("GET")
	apiCreate.Handle("/ems-personas", api.Middleware(http.HandlerFunc(emsPersonaHandler.CreateEMSPersonaHandler))).Methods("POST")
	apiCreate.Handle("/ems-personas/{id}", api.Middleware(http.HandlerFunc(emsPersonaHandler.GetEMSPersonaByIDHandler))).Methods("GET")
	apiCreate.Handle("/ems-personas/{id}", api.Middleware(http.HandlerFunc(emsPersonaHandler.UpdateEMSPersonaHandler))).Methods("PUT")
	apiCreate.Handle("/ems-personas/{id}", api.Middleware(http.HandlerFunc(emsPersonaHandler.DeleteEMSPersonaHandler))).Methods("DELETE")

	// EMS Vehicle routes
	apiCreate.Handle("/ems-vehicles", api.Middleware(http.HandlerFunc(emsVehicleHandler.GetEMSVehiclesHandler))).Methods("GET")
	apiCreate.Handle("/ems-vehicles", api.Middleware(http.HandlerFunc(emsVehicleHandler.CreateEMSVehicleHandler))).Methods("POST")
	apiCreate.Handle("/ems-vehicles/{id}", api.Middleware(http.HandlerFunc(emsVehicleHandler.GetEMSVehicleByIDHandler))).Methods("GET")
	apiCreate.Handle("/ems-vehicles/{id}", api.Middleware(http.HandlerFunc(emsVehicleHandler.UpdateEMSVehicleHandler))).Methods("PUT")
	apiCreate.Handle("/ems-vehicles/{id}", api.Middleware(http.HandlerFunc(emsVehicleHandler.DeleteEMSVehicleHandler))).Methods("DELETE")

	// Component Management routes
	apiCreate.Handle("/components", api.Middleware(http.HandlerFunc(componentHandler.CreateComponentHandler))).Methods("POST")
	apiCreate.Handle("/components", api.Middleware(http.HandlerFunc(componentHandler.GetComponentsHandler))).Methods("GET")
	apiCreate.Handle("/components/category/{category}", api.Middleware(http.HandlerFunc(componentHandler.GetComponentsByCategoryHandler))).Methods("GET")
	apiCreate.Handle("/components/initialize-defaults", api.Middleware(http.HandlerFunc(componentHandler.InitializeDefaultComponentsHandler))).Methods("POST")
	apiCreate.Handle("/components/{componentId}", api.Middleware(http.HandlerFunc(componentHandler.GetComponentHandler))).Methods("GET")
	apiCreate.Handle("/components/{componentId}", api.Middleware(http.HandlerFunc(componentHandler.UpdateComponentHandler))).Methods("PUT")
	apiCreate.Handle("/components/{componentId}", api.Middleware(http.HandlerFunc(componentHandler.DeleteComponentHandler))).Methods("DELETE")

	// Template Management routes
	apiCreate.Handle("/templates", api.Middleware(http.HandlerFunc(templateHandler.CreateTemplateHandler))).Methods("POST")
	apiCreate.Handle("/templates", api.Middleware(http.HandlerFunc(templateHandler.GetTemplatesHandler))).Methods("GET")
	apiCreate.Handle("/templates/defaults", api.Middleware(http.HandlerFunc(templateHandler.GetDefaultTemplatesHandler))).Methods("GET")
	apiCreate.Handle("/templates/defaults/resolved", api.Middleware(http.HandlerFunc(templateHandler.GetDefaultTemplatesResolvedHandler))).Methods("GET")
	apiCreate.Handle("/templates/category/{category}", api.Middleware(http.HandlerFunc(templateHandler.GetTemplatesByCategoryHandler))).Methods("GET")
	apiCreate.Handle("/templates/initialize-defaults", api.Middleware(http.HandlerFunc(templateHandler.InitializeDefaultTemplatesHandler))).Methods("POST")
	apiCreate.Handle("/templates/{templateId}", api.Middleware(http.HandlerFunc(templateHandler.GetTemplateHandler))).Methods("GET")
	apiCreate.Handle("/templates/{templateId}", api.Middleware(http.HandlerFunc(templateHandler.UpdateTemplateHandler))).Methods("PUT")
	apiCreate.Handle("/templates/{templateId}", api.Middleware(http.HandlerFunc(templateHandler.DeleteTemplateHandler))).Methods("DELETE")

	// Template Migration routes
	apiCreate.Handle("/templates/migrate/community/{communityId}", api.Middleware(http.HandlerFunc(templateMigrationHandler.MigrateCommunityTemplatesHandler))).Methods("POST")
	apiCreate.Handle("/templates/migrate/all", api.Middleware(http.HandlerFunc(templateMigrationHandler.MigrateAllCommunitiesTemplatesHandler))).Methods("POST")
	apiCreate.Handle("/templates/migrate/status", api.Middleware(http.HandlerFunc(templateMigrationHandler.GetMigrationStatusHandler))).Methods("GET")

	// Department Template routes
	apiCreate.Handle("/community/{communityId}/departments/with-template", api.Middleware(http.HandlerFunc(departmentTemplateHandler.CreateDepartmentWithTemplateHandler))).Methods("POST")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/template", api.Middleware(http.HandlerFunc(departmentTemplateHandler.UpdateDepartmentTemplateHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/template", api.Middleware(http.HandlerFunc(departmentTemplateHandler.GetDepartmentTemplateHandler))).Methods("GET")

	// Department Medical Component routes (focused testing)
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/medical-component", api.Middleware(http.HandlerFunc(emsMedicalHandler.UpdateEMSMedicalComponentHandler))).Methods("PUT")
	apiCreate.Handle("/community/{communityId}/departments/{departmentId}/medical-component", api.Middleware(http.HandlerFunc(emsMedicalHandler.GetDepartmentMedicalComponentStatusHandler))).Methods("GET")

	apiCreate.Handle("/spotlight", api.Middleware(http.HandlerFunc(s.SpotlightHandler))).Methods("GET")
	apiCreate.Handle("/spotlight", api.Middleware(http.HandlerFunc(s.SpotlightCreateHandler))).Methods("POST")

	apiCreate.Handle("/invite/{invite_code}", api.Middleware(http.HandlerFunc(ic.InviteCodeByCodeHandler))).Methods("GET")

	apiCreate.Handle("/report", api.Middleware(http.HandlerFunc(report.CreateReportHandler))).Methods("POST")
	apiCreate.Handle("/report/open", api.Middleware(http.HandlerFunc(report.OpenReportHandler))).Methods("GET")
	apiCreate.Handle("/report/targets", api.Middleware(http.HandlerFunc(report.ReportableTargetsHandler))).Methods("GET")

	apiCreate.Handle("/search/communities", api.Middleware(http.HandlerFunc(search.SearchCommunityHandler))).Methods("GET")
	apiCreate.Handle("/search", api.Middleware(http.HandlerFunc(search.SearchHandler))).Methods("GET")

	apiV2.Handle("/search/users", api.Middleware(http.HandlerFunc(search.SearchUsersHandlerV2))).Methods("GET")

	apiCreate.Handle("/generate-signature", api.Middleware(http.HandlerFunc(cloudinaryHandler.GenerateSignature))).Methods("POST")
	// Which storage clients upload to (server-driven, so flipping IMAGE_STORAGE
	// needs no client release), and signed direct uploads to R2 when that is it.
	apiCreate.Handle("/storage/config", api.Middleware(http.HandlerFunc(storage.GetStorageConfigHandler))).Methods("GET")
	apiCreate.Handle("/storage/upload-url", api.Middleware(http.HandlerFunc(storage.CreateUploadURLHandler))).Methods("POST")

	apiCreate.Handle("/success", http.HandlerFunc(u.handleSuccessRedirect)).Methods("GET")
	apiCreate.Handle("/cancel", http.HandlerFunc(u.handleCancelRedirect)).Methods("GET")
	apiCreate.Handle("/webhook-subscription-deleted", http.HandlerFunc(u.HandleRevenueCatWebhook)).Methods("POST")
	apiCreate.Handle("/webhook/stripe", http.HandlerFunc(u.HandleStripeWebhook)).Methods("POST")

	// Subscription tier routes (public - no auth required)
	apiCreate.Handle("/subscription/tiers", http.HandlerFunc(u.GetSubscriptionTiersHandler)).Methods("GET")
	apiCreate.Handle("/subscription/community-tiers", http.HandlerFunc(u.GetCommunityTiersHandler)).Methods("GET")

	// Additional subscription management routes
	apiCreate.Handle("/user/check-subscription-source", api.Middleware(http.HandlerFunc(u.CheckSubscriptionSourceHandler))).Methods("POST")
	apiCreate.Handle("/user/create-portal-session", api.Middleware(http.HandlerFunc(u.CreatePortalSessionHandler))).Methods("POST")
	apiCreate.Handle("/community/create-checkout-session", api.Middleware(http.HandlerFunc(c.CreateCommunityCheckoutSessionHandler))).Methods("POST")

	// Websocket routes
	ws.Handle("/notifications", api.Middleware(http.HandlerFunc(HandleNotificationsWebSocket))).Methods("GET")

	// Feature Request routes
	featureRequest := FeatureRequestHandler{
		DB:      databases.NewFeatureRequestDatabase(a.dbHelper),
		VDB:     databases.NewFeatureRequestVoteDatabase(a.dbHelper),
		UDB:     databases.NewUserDatabase(a.dbHelper),
		AdminDB: databases.NewAdminDatabase(a.dbHelper),
		AADB:    databases.NewAdminActivityDatabase(a.dbHelper),
	}

	// Public feature request routes (no auth required)
	apiV2.Handle("/feature-requests", http.HandlerFunc(featureRequest.ListFeatureRequestsHandler)).Methods("GET")
	apiCreate.Handle("/feature-requests/{id}", http.HandlerFunc(featureRequest.GetFeatureRequestHandler)).Methods("GET")

	// Authenticated feature request routes
	apiCreate.Handle("/feature-requests", api.Middleware(http.HandlerFunc(featureRequest.CreateFeatureRequestHandler))).Methods("POST")
	apiCreate.Handle("/feature-requests/{id}", api.Middleware(http.HandlerFunc(featureRequest.UpdateFeatureRequestHandler))).Methods("PUT")
	apiCreate.Handle("/feature-requests/{id}", api.Middleware(http.HandlerFunc(featureRequest.DeleteFeatureRequestHandler))).Methods("DELETE")
	apiCreate.Handle("/feature-requests/{id}/vote", api.Middleware(http.HandlerFunc(featureRequest.ToggleVoteHandler))).Methods("POST")
	apiCreate.Handle("/feature-requests/{id}/comments", api.Middleware(http.HandlerFunc(featureRequest.AddCommentHandler))).Methods("POST")
	apiCreate.Handle("/feature-requests/{id}/comments/{commentId}", api.Middleware(http.HandlerFunc(featureRequest.UpdateCommentHandler))).Methods("PUT")
	apiCreate.Handle("/feature-requests/{id}/comments/{commentId}", api.Middleware(http.HandlerFunc(featureRequest.DeleteCommentHandler))).Methods("DELETE")
	apiCreate.Handle("/feature-requests/{id}/status", api.Middleware(http.HandlerFunc(featureRequest.UpdateStatusHandler))).Methods("PUT")
	apiCreate.Handle("/feature-requests/{targetId}/merge", api.Middleware(http.HandlerFunc(featureRequest.MergeHandler))).Methods("POST")

	// Content Creator Program routes
	contentCreator := ContentCreator{
		AppDB:   databases.NewContentCreatorApplicationDatabase(a.dbHelper),
		CCDB:    databases.NewContentCreatorDatabase(a.dbHelper),
		EntDB:   databases.NewContentCreatorEntitlementDatabase(a.dbHelper),
		SnapDB:  databases.NewContentCreatorSnapshotDatabase(a.dbHelper),
		UDB:     databases.NewUserDatabase(a.dbHelper),
		CDB:     databases.NewCommunityDatabase(a.dbHelper),
		AdminDB: databases.NewAdminDatabase(a.dbHelper),
		AuditDB: databases.NewAdminAuditDatabase(a.dbHelper),
	}

	// Public content creator routes (no auth required)
	apiCreate.Handle("/content-creators", http.HandlerFunc(contentCreator.GetContentCreatorsHandler)).Methods("GET")
	apiCreate.Handle("/content-creators/check-slug", http.HandlerFunc(contentCreator.CheckSlugAvailabilityHandler)).Methods("GET")
	apiCreate.Handle("/content-creators/stats", http.HandlerFunc(contentCreator.GetContentCreatorStatsHandler)).Methods("GET")

	// Authenticated content creator routes (must be before {slug} route)
	apiCreate.Handle("/content-creator-applications", http.HandlerFunc(contentCreator.CreateApplicationHandler)).Methods("POST")
	apiCreate.Handle("/content-creator-applications/me", http.HandlerFunc(contentCreator.GetMyApplicationHandler)).Methods("GET")
	apiCreate.Handle("/content-creator-applications/me", http.HandlerFunc(contentCreator.WithdrawApplicationHandler)).Methods("DELETE")
	apiCreate.Handle("/content-creators/me", http.HandlerFunc(contentCreator.UpdateMyProfileHandler)).Methods("PUT")
	apiCreate.Handle("/content-creators/me/removal-request", http.HandlerFunc(contentCreator.RequestRemovalHandler)).Methods("POST")
	apiCreate.Handle("/content-creators/me/owned-communities", http.HandlerFunc(contentCreator.GetOwnedCommunitiesHandler)).Methods("GET")
	apiCreate.Handle("/content-creators/me/community-promotion", http.HandlerFunc(contentCreator.ApplyCommunityPromotionHandler)).Methods("POST")
	// Moves an already-applied community promotion to another owned community.
	// Capped at a few lifetime transfers; admins can raise the cap below.
	apiCreate.Handle("/content-creators/me/community-promotion/transfer", http.HandlerFunc(contentCreator.TransferCommunityPromotionHandler)).Methods("POST")
	apiCreate.Handle("/content-creators/me/sync", http.HandlerFunc(contentCreator.SyncFollowersHandler)).Methods("POST")
	// Platform maintenance for an approved creator: re-read one platform's
	// follower count, or prove a handle that has changed. The live handle keeps
	// working until the new one is verified, so these never take a creator's
	// profile offline. See contentcreator_resync.go.
	apiCreate.Handle("/content-creators/me/platforms/{index}/resync", http.HandlerFunc(contentCreator.ResyncPlatformHandler)).Methods("POST")
	apiCreate.Handle("/content-creators/me/platforms/{index}/reverify-start", http.HandlerFunc(contentCreator.ReverifyStartHandler)).Methods("POST")
	apiCreate.Handle("/content-creators/me/platforms/{index}/reverify-check", http.HandlerFunc(contentCreator.ReverifyCheckHandler)).Methods("POST")

	// Public content creator route with slug param (must be after /me routes)
	apiCreate.Handle("/content-creators/{slug}", http.HandlerFunc(contentCreator.GetContentCreatorBySlugHandler)).Methods("GET")

	// Admin content creator routes
	apiCreate.Handle("/admin/content-creator-applications", http.HandlerFunc(contentCreator.AdminGetApplicationsHandler)).Methods("GET")
	apiCreate.Handle("/admin/content-creator-applications/{id}", http.HandlerFunc(contentCreator.AdminGetApplicationHandler)).Methods("GET")
	apiCreate.Handle("/admin/content-creator-applications/{id}/approve", http.HandlerFunc(contentCreator.AdminApproveApplicationHandler)).Methods("POST")
	apiCreate.Handle("/admin/content-creator-applications/{id}/reject", http.HandlerFunc(contentCreator.AdminRejectApplicationHandler)).Methods("POST")
	apiCreate.Handle("/admin/content-creators", http.HandlerFunc(contentCreator.AdminGetCreatorsHandler)).Methods("GET")
	apiCreate.Handle("/admin/content-creators/analytics", http.HandlerFunc(contentCreator.AdminGetAnalyticsHandler)).Methods("GET")
	apiCreate.Handle("/admin/content-creators/grace-period", http.HandlerFunc(contentCreator.AdminGetGracePeriodCreatorsHandler)).Methods("GET")
	apiCreate.Handle("/admin/content-creators/sync-all", http.HandlerFunc(contentCreator.AdminTriggerSyncAllHandler)).Methods("POST")
	// Dry run by default; pass ?send=true to actually deliver.
	apiCreate.Handle("/admin/content-creators/notify-tier-upgrade", http.HandlerFunc(contentCreator.AdminNotifyTierUpgradeHandler)).Methods("POST")
	// Dry run by default; pass ?apply=true to write. Idempotent.
	apiCreate.Handle("/admin/content-creators/backfill-tiers", http.HandlerFunc(contentCreator.AdminBackfillCreatorTiersHandler)).Methods("POST")
	// Channel ownership verification. The applicant drives the first two from
	// their own dashboard; the admin route covers platforms with no public API.
	apiCreate.Handle("/content-creator-applications/me/platforms/{index}/verify-start", http.HandlerFunc(contentCreator.StartChannelVerificationHandler)).Methods("POST")
	apiCreate.Handle("/content-creator-applications/me/platforms/{index}/verify-check", http.HandlerFunc(contentCreator.CheckChannelVerificationHandler)).Methods("POST")
	apiCreate.Handle("/admin/content-creator-applications/{id}/platforms/{index}/verify", http.HandlerFunc(contentCreator.AdminVerifyPlatformHandler)).Methods("POST")
	// The same manual fallback for an APPROVED creator, which is where a
	// blocked platform leaves a handle change stuck waiting for a code we
	// cannot read.
	apiCreate.Handle("/admin/content-creators/{id}/platforms/{index}/verify", http.HandlerFunc(contentCreator.AdminVerifyCreatorPlatformHandler)).Methods("POST")
	// Manual pass/fail of any individual automated check, for platforms with no
	// public API or when a reviewer knows something the checks cannot see.
	apiCreate.Handle("/admin/content-creator-applications/{id}/checks/override", http.HandlerFunc(contentCreator.AdminOverrideCheckHandler)).Methods("POST")
	// Re-run checks on demand rather than waiting for the 4-hourly sweep.
	// Optional ?key= narrows it to one check.
	apiCreate.Handle("/admin/content-creator-applications/{id}/rescreen", http.HandlerFunc(contentCreator.AdminRescreenApplicationHandler)).Methods("POST")
	// The human half of review: judgement calls the automated checks cannot make.
	apiCreate.Handle("/admin/content-creator-applications/{id}/review-checklist", http.HandlerFunc(contentCreator.AdminSetReviewChecklistHandler)).Methods("POST")
	// Approvals are reversible while the application is still open.
	apiCreate.Handle("/admin/content-creator-applications/{id}/withdraw-approval", http.HandlerFunc(contentCreator.AdminWithdrawApprovalHandler)).Methods("POST")
	apiCreate.Handle("/admin/content-creators/{id}", http.HandlerFunc(contentCreator.AdminUpdateCreatorHandler)).Methods("PATCH")
	apiCreate.Handle("/admin/content-creators/{id}/warn", http.HandlerFunc(contentCreator.AdminWarnCreatorHandler)).Methods("POST")
	apiCreate.Handle("/admin/content-creators/{id}/remove", http.HandlerFunc(contentCreator.AdminRemoveCreatorHandler)).Methods("POST")
	apiCreate.Handle("/admin/content-creators/{id}/entitlements", http.HandlerFunc(contentCreator.AdminGrantEntitlementHandler)).Methods("POST")
	// Raises the creator's lifetime community-promotion transfer allowance.
	apiCreate.Handle("/admin/content-creators/{id}/transfers", http.HandlerFunc(contentCreator.AdminGrantCreatorTransfersHandler)).Methods("POST")

	// Initialize and store the content creator scheduler
	a.Scheduler = scheduler.NewScheduler(
		contentCreator.CCDB,
		contentCreator.SnapDB,
		contentCreator.EntDB,
		contentCreator.UDB,
		contentCreator.CDB,
		databases.NewSchedulerLockDatabase(a.dbHelper),
		a.dbHelper,
		economy.SDB,
		economy.IDB,
		economy.CivDB,
		databases.NewCourtCaseDatabase(a.dbHelper),
		databases.NewArrestReportDatabase(a.dbHelper),
		databases.NewBotHealthDatabase(a.dbHelper),
	)
	// Developer API webhook delivery. Wired separately so a deployment without
	// the Developer API never registers the job.
	a.Scheduler.WithDeveloperWebhooks(
		devAPI.WebhookDB,
		devAPI.WebhookDeliveryDB,
		devAPI.EventDB,
		devAPI.GrantDB,
		devAPI.KeyDB,
		devAPI.AccountDB,
	)

	// Keeps the shift on members' lock screens current while the app is
	// suspended, and takes it down when the shift ended elsewhere.
	a.Scheduler.WithShiftPush(economy.Shift)

	// Re-screen creator applications every 4 hours: resolve each channel, look
	// for the ownership code, read the real follower count, and email admins only
	// once an application has passed. Registered from here rather than inside the
	// scheduler because the work needs the application store and the creator
	// email helpers, which live in this package.
	//
	// 4 hours rather than hourly: the slow step is a human editing their channel
	// description, and each pass costs platform API quota per application.
	const applicationScreeningSchedule = "0 */4 * * *"
	a.Scheduler.AddJob("screenCreatorApplications", applicationScreeningSchedule, func() {
		a.Scheduler.RunLocked("screenCreatorApplications", "creator_application_screening_job",
			10*time.Minute, func(ctx context.Context) error {
				n, err := contentCreator.ScreenPendingApplications(ctx)
				if err != nil {
					return err
				}
				zap.S().Infow("screened creator applications", "count", n)
				return nil
			})
	})

	// Metrics dashboard
	r.HandleFunc("/metrics-dashboard", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "./docs/metrics-dashboard.html")
	}).Methods("GET")

	// swagger docs hosted at "/"
	r.PathPrefix("/").Handler(http.StripPrefix("/", http.FileServer(http.Dir("./docs/"))))
	return r
}

// Initialize is invoked by main to connect with the database and create a router
func (a *App) Initialize() error {

	client, err := databases.NewClient(&a.Config)
	if err != nil {
		// if we fail to create a new database client, then kill the pod
		zap.S().With(err).Error("failed to create new client")
		return err
	}

	a.dbHelper = databases.NewDatabase(&a.Config, client)
	err = client.Connect()
	if err != nil {
		// if we fail to connect to the database, then kill the pod
		zap.S().With(err).Error("failed to connect to database")
		return err
	}
	zap.S().Info("police-cad-api has connected to the database")

	// initialize stripe
	stripeKey := os.Getenv("STRIPE_SECRET_KEY")
	if stripeKey == "" {
		return fmt.Errorf("stripe secret key is not set")
	}
	stripe.Key = stripeKey

	// seed head admin (optional)
	if err := databases.EnsureHeadAdmin(a.dbHelper); err != nil {
		zap.S().Errorw("failed to ensure head admin", "error", err)
	}

	// initialize api router
	a.initializeRoutes()
	return nil

}

func (a *App) initializeRoutes() {
	a.Router = a.New()
}

func healthCheckHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	b, _ := json.Marshal(models.HealthCheckResponse{
		Alive: true,
	})
	_, _ = io.WriteString(w, string(b))
}

// schedulerHealthHandler returns the per-job run history captured by the
// in-process scheduler. Public (no auth) so an uptime monitor can poll it,
// but it only exposes timestamps + counts + the last error message — no
// PII, no auth context.
//
// Top-level fields:
//
//	alive: bool — does the scheduler have any registered jobs?
//	nowAt: ISO timestamp of the response (anchor for staleness math)
//	jobs:  { [jobName]: JobStat } — see scheduler.JobStat
func (a *App) schedulerHealthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if a.Scheduler == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"alive": false,
			"error": "scheduler not initialized",
		})
		return
	}
	stats := a.Scheduler.SnapshotJobStats()
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"alive": len(stats) > 0,
		"nowAt": time.Now().UTC().Format(time.RFC3339),
		"jobs":  stats,
	})
}

// isAllowedCorsOrigin reports whether we should echo this Origin back in the
// Access-Control-Allow-Origin header. We trust our own site on any
// linespolice-cad.com host (apex, www, app, or a Cloudflare-fronted subdomain),
// the dev Heroku app, and local development hosts.
//
// We must echo the EXACT origin (never "*") because we also send
// Access-Control-Allow-Credentials: true, and the browser rejects the illegal
// "*" + credentials combination — which is what was silently breaking every
// browser fetch from the site (mobile is native, so it was unaffected).
func isAllowedCorsOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "linespolice-cad.com" || strings.HasSuffix(host, ".linespolice-cad.com"):
		return true
	case host == "police-cad-dev.herokuapp.com":
		return true
	case host == "localhost" || host == "127.0.0.1":
		return true
	}
	return false
}

// CorsMiddleware is a middleware that adds CORS headers to the response
func CorsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Echo the request's Origin when it's one of our own domains. Falls back
		// to the canonical site origin (a SPECIFIC origin, never "*") so the
		// Allow-Credentials: true header stays valid.
		origin := r.Header.Get("Origin")
		if isAllowedCorsOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
		} else {
			w.Header().Set("Access-Control-Allow-Origin", "https://www.linespolice-cad.com")
		}
		w.Header().Add("Vary", "Origin")

		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-User-ID, X-API-Key")
		w.Header().Set("Access-Control-Allow-Credentials", "true")

		// Handle preflight requests
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}
