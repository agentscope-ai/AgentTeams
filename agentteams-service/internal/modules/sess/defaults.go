package sess

// Recommended session-plane policy defaults. The ownership and model-visible
// event scope are settled; the remaining policy choices below are
// implementation defaults awaiting explicit confirmation, not approved
// decisions. They live in one file so the slice can follow the decision record
// once it lands.
const (
	// Resume defaults to a tail plus explicit omissions.
	DefaultResumePolicy = "tail_with_omissions"
	// E2EE sessions are metadata-only by default; plaintext opt-in is
	// intentionally not implemented (see resolveContentMode).
	DefaultE2EEPolicy = ContentModeMetadataOnly
	// Default readers: L1 plus task participants. Visibility columns/tags are
	// present; enforcement is a later slice.
	DefaultVisibilityPolicy = "l1_task_participants"
	// 90 days hot; RetentionPolicy.HotDays is the configurable knob.
	DefaultRetentionPolicy = "hot_90d_archive"
	// Without a service DB, degrade honestly to native-only; never create a
	// second local authority.
	DefaultLiteMode = "native_only"
	// No automatic transcript/summary import into PC memory.
	DefaultPCMemoryImport = "off"
	// Pi remains deferred until its session registration probe is available.
	DefaultPiM2Scope = "deferred"
	// Grants stay reader-only (human/team); exporter is not opened.
	DefaultGrantPolicy = "reader_only"
)
