package main

import (
	"fmt"
	"strconv"
	"strings"
)

// streamableStatelessSettings resolves whether Streamable HTTP runs in
// stateless mode. An explicit CLI flag (including -stateless=false) takes
// precedence over DB_MCP_STATELESS. Invalid env values fail closed for the
// streamable transport and are ignored on other transports.
func streamableStatelessSettings(transport string, flagVal, flagSet bool, envVal string) (bool, string, error) {
	envTrimmed := strings.TrimSpace(envVal)
	var enabled bool
	if flagSet {
		enabled = flagVal
	} else if envTrimmed != "" {
		parsed, err := strconv.ParseBool(envTrimmed)
		if err != nil {
			if transport != "streamable" {
				return false, "", nil
			}
			return false, "", fmt.Errorf("invalid DB_MCP_STATELESS value %q: must be a boolean (true, false, 1, 0)", envTrimmed)
		}
		enabled = parsed
	}
	if !enabled {
		return false, "", nil
	}
	if transport != "streamable" {
		return false, "stateless mode (-stateless / DB_MCP_STATELESS) is ignored: it applies only to the streamable HTTP transport", nil
	}
	return true, "", nil
}
