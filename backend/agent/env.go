package agent

import "mike/pkg/subproc"

// agentEnvNames lists the variables an agent subprocess and its children may inherit. All other
// names are dropped, so a server credential never reaches the child.
var agentEnvNames = map[string]bool{
	"PATH":    true, // resolved via exec.LookPath
	"HOME":    true, // used for config and credentials
	"USER":    true,
	"LOGNAME": true,
	"SHELL":   true,
	"TERM":    true,
	"LANG":    true,
	"TZ":      true,
	"TMPDIR":  true,
	"TMP":     true,
	"TEMP":    true,
	// These three variables provide the trust store used for TLS verification.
	"SSL_CERT_FILE":       true,
	"SSL_CERT_DIR":        true,
	"NODE_EXTRA_CA_CERTS": true,
}

// agentEnvPrefixes lists the prefixes an agent may inherit; LC_ covers the locale settings.
var agentEnvPrefixes = []string{"LC_"}

// isAgentSafeEnv is the allowlist decision over agentEnvNames and agentEnvPrefixes.
var isAgentSafeEnv = subproc.Allows(agentEnvNames, agentEnvPrefixes)

// SafeAgentEnv is the agent family's environment allowlist. It combines inherited server variables
// with extras; an extra wins over an inherited name. A provider credential travels in extras. Git,
// podman, and terminal children use their own allowlists.
func SafeAgentEnv(extras ...string) []string {
	// KeepEmpty keeps an empty value distinct from an unset variable, which the adapter reads.
	return append(subproc.Inherit(isAgentSafeEnv, subproc.KeepEmpty), extras...)
}
