package v1

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

const MaxEngineConfigurationBytes = 32 << 10

// ValidateRecoveryObservation bounds a single authenticated read-only
// recovery reply to leave room in the 64 KiB task envelope. The returned
// command contains credentials and must be protected like native config.
func ValidateRecoveryObservation(engineID string, recovery *EngineRecovery) error {
	if recovery == nil || recovery.EngineID != engineID || ValidateEngineRecovery([]*EngineRecovery{recovery}) != nil {
		return errors.New("invalid recovery observation")
	}
	encoded, err := json.Marshal(recovery)
	if err != nil || len(encoded) > 40<<10 {
		return errors.New("recovery observation too large")
	}
	return nil
}

// ValidateEngineConfiguration validates native files without modifying their content.
func ValidateEngineConfiguration(name string, config *EngineConfiguration) error {
	if config == nil || config.Revision == 0 || config.Revision > 1<<53-1 || len(config.Files) == 0 || len(config.Files) > 34 {
		return errors.New("invalid engine configuration")
	}
	total := 0
	seen := map[string]bool{}
	for _, file := range config.Files {
		if file == nil || len(file.Name) == 0 || len(file.Name) > 96 || seen[file.Name] {
			return errors.New("invalid configuration file")
		}
		seen[file.Name] = true
		for _, ch := range file.Name {
			if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_' || ch == '.') {
				return errors.New("invalid configuration filename")
			}
		}
		total += len(file.Content)
		if len(file.Content) == 0 || total > MaxEngineConfigurationBytes {
			return errors.New("configuration too large")
		}
		if name == "realm" {
			if len(config.Files) != 1 || file.Name != "config.toml" {
				return errors.New("invalid realm configuration")
			}
			// Realm's managed format has only network endpoints and fixed log/network
			// options. Reject anything outside that format at the trust boundary.
			section := ""
			seenUDPTimeout := false
			for _, line := range strings.Split(file.Content, "\n") {
				line = strings.TrimSpace(line)
				switch line {
				case "[log]", "[network]", "[[endpoints]]":
					section = line
				}
				if raw, ok := strings.CutPrefix(line, "udp_timeout = "); ok {
					timeout, err := strconv.ParseUint(raw, 10, 32)
					if section != "[network]" || seenUDPTimeout || err != nil || timeout < 1 || timeout > 900 || strconv.FormatUint(timeout, 10) != raw {
						return errors.New("invalid realm UDP timeout")
					}
					seenUDPTimeout = true
					continue
				}
				if line == "" || line == "[log]" || line == "[network]" || line == "[[endpoints]]" || line == `level = "off"` || line == "no_tcp = false" || line == "use_udp = false" || line == "network = { no_tcp = true, use_udp = true }" {
					continue
				}
				if !strings.HasPrefix(line, `listen = "`) && !strings.HasPrefix(line, `remote = "`) {
					return errors.New("invalid realm configuration field")
				}
			}
			continue
		}
		if name != "sing-box" && name != "xray" || !strings.HasSuffix(file.Name, ".json") {
			return errors.New("invalid JSON configuration")
		}
		if !json.Valid([]byte(file.Content)) {
			return errors.New("invalid JSON configuration content")
		}
	}

	encoded, err := json.Marshal(config)
	if err != nil {
		return err
	}
	if len(encoded) > 48<<10 {
		return errors.New("encoded configuration too large")
	}
	return nil
}
