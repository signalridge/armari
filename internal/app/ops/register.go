package ops

import (
	"github.com/signalridge/armari/internal/app/op"
)

// Deps bundles all domain dependencies required to register armari operations.
// When any domain sub-struct leaves CommonDeps fields unset, RegisterAll fills
// them from Common automatically.
type Deps struct {
	Common       CommonDeps
	Annotations  AnnotationDeps
	App          AppDeps
	Attachments  AttachmentDeps
	Auth         AuthDeps
	Cite         CiteDeps
	Collections  CollectionDeps
	Discover     DiscoverDeps
	Extract      ExtractDeps
	Graph        GraphDeps
	Imports      ImportDeps
	Jobs         JobDeps
	Library      LibraryDeps
	Locale       LocaleDeps
	Metadata     MetadataDeps
	Models       ModelDeps
	Notes        NoteDeps
	Paper        PaperDeps
	Privacy      PrivacyDeps
	References   ReferenceDeps
	Scrape       ScrapeDeps
	Search       SearchDeps
	Secrets      SecretDeps
	Settings     SettingDeps
	Skill        SkillDeps
	SmartFilters SmartFilterDeps
	Subscription SubscriptionDeps
	Sync         SyncDeps
	Tags         TagDeps
}

func fillCommon(target *CommonDeps, fallback CommonDeps) {
	if target.DB == nil {
		target.DB = fallback.DB
	}
	if target.DataDir == "" {
		target.DataDir = fallback.DataDir
	}
	if target.LibraryDir == "" {
		target.LibraryDir = fallback.LibraryDir
	}
	if target.LibraryDirFn == nil {
		target.LibraryDirFn = fallback.LibraryDirFn
	}
	if target.BoundLibraryID == "" {
		target.BoundLibraryID = fallback.BoundLibraryID
	}
	if target.LibraryLookup == nil {
		target.LibraryLookup = fallback.LibraryLookup
	}
	if target.Queue == nil {
		target.Queue = fallback.Queue
	}
	if target.Events == nil {
		target.Events = fallback.Events
	}
	if target.Privacy == nil {
		target.Privacy = fallback.Privacy
	}
	if target.Receipts == nil {
		target.Receipts = fallback.Receipts
	}
	if target.Now == nil {
		target.Now = fallback.Now
	}
}

// RegisterAll registers all operation handlers on r.
func RegisterAll(r *op.Registry, deps Deps) error {
	common := deps.Common

	deps.Paper.normalize(common)
	for _, target := range []*CommonDeps{
		&deps.Annotations.CommonDeps,
		&deps.Attachments.CommonDeps,
		&deps.Cite.CommonDeps,
		&deps.Collections.CommonDeps,
		&deps.Graph.CommonDeps,
		&deps.Imports.CommonDeps,
		&deps.Library.CommonDeps,
		&deps.Metadata.CommonDeps,
		&deps.Models.CommonDeps,
		&deps.Notes.CommonDeps,
		&deps.References.CommonDeps,
		&deps.Scrape.CommonDeps,
		&deps.Skill.CommonDeps,
		&deps.SmartFilters.CommonDeps,
		&deps.Sync.CommonDeps,
		&deps.Tags.CommonDeps,
	} {
		fillCommon(target, common)
	}

	if deps.Paper.Papers != nil && deps.Scrape.Papers == nil {
		deps.Scrape.Papers = deps.Paper.Papers
	}

	for _, fn := range []func() error{
		func() error { return RegisterApp(r, deps.App) },
		func() error { return RegisterAuth(r, deps.Auth) },
		func() error { return RegisterCite(r, deps.Cite) },
		func() error { return RegisterDiscover(r, deps.Discover) },
		func() error { return RegisterExtract(r, deps.Extract) },
		func() error { return RegisterGraph(r, deps.Graph) },
		func() error { return RegisterJobs(r, deps.Jobs) },
		func() error { return RegisterLibrary(r, deps.Library) },
		func() error { return RegisterLocale(r, deps.Locale) },
		func() error { return RegisterModels(r, deps.Models) },
		func() error { return RegisterPaper(r, deps.Paper) },
		func() error { return RegisterPrivacy(r, deps.Privacy) },
		func() error { return RegisterScrape(r, deps.Scrape) },
		func() error { return RegisterSearch(r, deps.Search) },
		func() error { return RegisterSecret(r, deps.Secrets) },
		func() error { return RegisterSettings(r, deps.Settings) },
		func() error { return RegisterSkill(r, deps.Skill) },
		func() error { return RegisterSubscription(r, deps.Subscription) },
		func() error { return RegisterSync(r, deps.Sync) },
		func() error { return RegisterAttachment(r, deps.Attachments) },
		func() error { return RegisterImport(r, deps.Imports) },
		func() error { return RegisterTag(r, deps.Tags) },
		func() error { return RegisterCollection(r, deps.Collections) },
		func() error { return RegisterSmartFilter(r, deps.SmartFilters) },
		func() error { return RegisterNote(r, deps.Notes) },
		func() error { return RegisterAnnotation(r, deps.Annotations) },
		func() error { return RegisterReference(r, deps.References) },
		func() error { return RegisterMetadata(r, deps.Metadata) },
	} {
		if err := fn(); err != nil {
			return err
		}
	}
	return nil
}

// ContractRegistry constructs an op.Registry containing all operation schemas
// without live database backends for contract verification and codegen.
func ContractRegistry() (*op.Registry, error) {
	r := op.NewRegistry()
	if err := RegisterAll(r, Deps{}); err != nil {
		return nil, err
	}
	return r, nil
}
