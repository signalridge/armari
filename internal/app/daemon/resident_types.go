package daemon

// ResidentBackupRequest is the wire payload for the resident.backup UDS call.
type ResidentBackupRequest struct {
	DestDir       string `json:"destDir"`
	LibraryDir    string `json:"libraryDir,omitempty"`
	IncludeLinked bool   `json:"includeLinked,omitempty"`
	AppVersion    string `json:"appVersion,omitempty"`
}

// ResidentRestoreRequest is the wire payload for the resident.restore UDS call.
type ResidentRestoreRequest struct {
	BackupDir  string `json:"backupDir"`
	NewDataDir string `json:"newDataDir"`
	LibraryDir string `json:"libraryDir,omitempty"`
}
