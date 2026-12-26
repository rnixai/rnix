package kernel

// loadProcHistory scans <baseDir>/data/steps/*/proc-info.json and returns a
// ProcessHistory populated with the most recent maxSize entries (sorted by CreatedAt).
// Missing or corrupt files are skipped with a warning log.
func loadProcHistory(baseDir string, maxSize int) (*ProcessHistory, error) {
	infos, err := loadAllProcInfos(baseDir)
	if err != nil {
		return nil, err
	}

	if len(infos) > maxSize {
		infos = infos[len(infos)-maxSize:]
	}

	return &ProcessHistory{
		entries: infos,
		maxSize: maxSize,
	}, nil
}
