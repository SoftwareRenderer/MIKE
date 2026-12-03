package agent

import "mike/pkg/subproc"

// agentEnvNames is the environment an agent subprocess may inherit: the variables an agent and its
// children need. Every other name is dropped, so a server credential never reaches the child.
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
	// These three carry the trust store a TLS verification needs.
	"SSL_CERT_FILE":       true,
	"SSL_CERT_DIR":        true,
	"NODE_EXTRA_CA_CERTS": true,
}

// agentEnvPrefixes lists the prefixes an agent may inherit; LC_ covers the locale settings.
var agentEnvPrefixes = []string{"LC_"}

// isAgentSafeEnv is the allowlist decision over agentEnvNames and agentEnvPrefixes.
var isAgentSafeEnv = subproc.Allows(agentEnvNames, agentEnvPrefixes)

// SafeAgentEnv is the agent family's environment allowlist: the inherited server variables plus
// extras, where an extra wins over an inherited name. A provider credential travels in extras. A git,
// podman or terminal child uses its own allowlist.
func SafeAgentEnv(extras ...string) []string {
	// KeepEmpty keeps an empty value distinct from an unset variable, which the adapter reads.
	return append(subproc.Inherit(isAgentSafeEnv, subproc.KeepEmpty), extras...)
}
