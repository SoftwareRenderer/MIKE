package store

import (
	"testing"

	"mike/backend/types"
)

func TestProjectSandboxColumnsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bare   func(*testing.T, *types.Project)
		seed   func(*types.Project)
		want   func(*testing.T, *types.Project)
		writes []struct {
			apply func(*Store) error
			want  func(*testing.T, *types.Project)
		}
	}{
		{
			name: "sandbox_enabled",
			bare: func(t *testing.T, p *types.Project) {
				if p.SandboxEnabled {
					t.Errorf("sandbox_enabled reads on for a project nobody enabled: %v", p.SandboxEnabled)
				}
			},
			seed: func(p *types.Project) { p.SandboxEnabled = true },
			want: func(t *testing.T, p *types.Project) {
				if !p.SandboxEnabled {
					t.Errorf("sandbox_enabled = false, want true — where a task runs is this one column")
				}
			},
			writes: []struct {
				apply func(*Store) error
				want  func(*testing.T, *types.Project)
			}{
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxEnabled("proj-col", false) },
					want: func(t *testing.T, p *types.Project) {
						if p.SandboxEnabled {
							t.Errorf("sandbox_enabled stayed on through the write that turned it off")
						}
					},
				},
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxEnabled("proj-col", true) },
					want: func(t *testing.T, p *types.Project) {
						if !p.SandboxEnabled {
							t.Errorf("sandbox_enabled stayed off through the write that turned it on")
						}
					},
				},
			},
		},
		{
			name: "sandbox_network_isolation",
			bare: func(t *testing.T, p *types.Project) {
				if p.SandboxNetworkIsolation {
					t.Errorf("sandbox_network_isolation reads on for a project nobody enabled")
				}
			},
			seed: func(p *types.Project) { p.SandboxNetworkIsolation = true },
			want: func(t *testing.T, p *types.Project) {
				if !p.SandboxNetworkIsolation {
					t.Errorf("sandbox_network_isolation = false, want true")
				}
			},
			writes: []struct {
				apply func(*Store) error
				want  func(*testing.T, *types.Project)
			}{
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxNetworkIsolation("proj-col", false) },
					want: func(t *testing.T, p *types.Project) {
						if p.SandboxNetworkIsolation {
							t.Errorf("sandbox_network_isolation stayed on through the write that turned it off")
						}
					},
				},
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxNetworkIsolation("proj-col", true) },
					want: func(t *testing.T, p *types.Project) {
						if !p.SandboxNetworkIsolation {
							t.Errorf("sandbox_network_isolation stayed off through the write that turned it on")
						}
					},
				},
			},
		},
		{
			// The empty string is a reset: the column goes NULL, which means "no project image",
			// not "the image this row held before".
			name: "sandbox_image",
			bare: func(t *testing.T, p *types.Project) {
				wantText(t, "sandbox_image", p.SandboxImage, "")
			},
			seed: func(p *types.Project) { p.SandboxImage = "docker.io/library/ubuntu:22.04" },
			want: func(t *testing.T, p *types.Project) {
				wantText(t, "sandbox_image", p.SandboxImage, "docker.io/library/ubuntu:22.04")
			},
			writes: []struct {
				apply func(*Store) error
				want  func(*testing.T, *types.Project)
			}{
				{
					apply: func(s *Store) error {
						return s.UpdateProjectSandboxImage("proj-col", "docker.io/library/alpine:3.19")
					},
					want: func(t *testing.T, p *types.Project) {
						wantText(t, "sandbox_image", p.SandboxImage, "docker.io/library/alpine:3.19")
					},
				},
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxImage("proj-col", "") },
					want: func(t *testing.T, p *types.Project) {
						wantText(t, "sandbox_image", p.SandboxImage, "")
					},
				},
			},
		},
		{
			name: "sandbox_dockerfile_path",
			bare: func(t *testing.T, p *types.Project) {
				wantText(t, "sandbox_dockerfile_path", p.SandboxDockerfilePath, "")
			},
			seed: func(p *types.Project) { p.SandboxDockerfilePath = "/tmp/repo/Dockerfile" },
			want: func(t *testing.T, p *types.Project) {
				wantText(t, "sandbox_dockerfile_path", p.SandboxDockerfilePath, "/tmp/repo/Dockerfile")
			},
			writes: []struct {
				apply func(*Store) error
				want  func(*testing.T, *types.Project)
			}{
				{
					apply: func(s *Store) error {
						return s.UpdateProjectSandboxDockerfilePath("proj-col", "/tmp/repo/Dockerfile.prod")
					},
					want: func(t *testing.T, p *types.Project) {
						wantText(t, "sandbox_dockerfile_path", p.SandboxDockerfilePath, "/tmp/repo/Dockerfile.prod")
					},
				},
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxDockerfilePath("proj-col", "") },
					want: func(t *testing.T, p *types.Project) {
						wantText(t, "sandbox_dockerfile_path", p.SandboxDockerfilePath, "")
					},
				},
			},
		},
		{
			// 0 is a decision here, not an absence: it means no cap, so the accessor must not
			// re-fill the default the insert fills.
			name: "sandbox_memory_limit",
			bare: func(t *testing.T, p *types.Project) {
				if p.SandboxMemoryLimit != types.DefaultSandboxMemoryLimitMB {
					t.Errorf("sandbox_memory_limit = %d on a project created without one, want the default %d",
						p.SandboxMemoryLimit, types.DefaultSandboxMemoryLimitMB)
				}
			},
			seed: func(p *types.Project) { p.SandboxMemoryLimit = 2048 },
			want: func(t *testing.T, p *types.Project) {
				if p.SandboxMemoryLimit != 2048 {
					t.Errorf("sandbox_memory_limit = %d, want the 2048 it was created with", p.SandboxMemoryLimit)
				}
			},
			writes: []struct {
				apply func(*Store) error
				want  func(*testing.T, *types.Project)
			}{
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxMemoryLimit("proj-col", 0) },
					want: func(t *testing.T, p *types.Project) {
						if p.SandboxMemoryLimit != 0 {
							t.Errorf("sandbox_memory_limit = %d after the write that lifted the cap, want 0", p.SandboxMemoryLimit)
						}
					},
				},
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxMemoryLimit("proj-col", 512) },
					want: func(t *testing.T, p *types.Project) {
						if p.SandboxMemoryLimit != 512 {
							t.Errorf("sandbox_memory_limit = %d, want 512", p.SandboxMemoryLimit)
						}
					},
				},
			},
		},
		{
			name: "sandbox_forward_ports",
			bare: func(t *testing.T, p *types.Project) {
				if len(p.ForwardPorts) != 0 {
					t.Errorf("ForwardPorts = %+v on a project created without any", p.ForwardPorts)
				}
			},
			seed: func(p *types.Project) {
				p.ForwardPorts = []types.PortForward{{ContainerPort: 80}, {ContainerPort: 3000}}
			},
			want: func(t *testing.T, p *types.Project) {
				if len(p.ForwardPorts) != 2 || p.ForwardPorts[0].ContainerPort != 80 || p.ForwardPorts[1].ContainerPort != 3000 {
					t.Errorf("ForwardPorts = %+v, want 80 and 3000", p.ForwardPorts)
				}
			},
			writes: []struct {
				apply func(*Store) error
				want  func(*testing.T, *types.Project)
			}{
				{
					apply: func(s *Store) error {
						return s.UpdateProjectSandboxForwardPorts("proj-col", []types.PortForward{{ContainerPort: 8080}})
					},
					want: func(t *testing.T, p *types.Project) {
						if len(p.ForwardPorts) != 1 || p.ForwardPorts[0].ContainerPort != 8080 {
							t.Errorf("ForwardPorts = %+v, want the single 8080 the write stored", p.ForwardPorts)
						}
					},
				},
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxForwardPorts("proj-col", nil) },
					want: func(t *testing.T, p *types.Project) {
						if len(p.ForwardPorts) != 0 {
							t.Errorf("ForwardPorts = %+v after the clear, want none", p.ForwardPorts)
						}
					},
				},
			},
		},
		{
			name: "sandbox_network_allowlist",
			bare: func(t *testing.T, p *types.Project) {
				if len(p.SandboxNetworkAllowlist) != 0 {
					t.Errorf("SandboxNetworkAllowlist = %v on a project created without one", p.SandboxNetworkAllowlist)
				}
			},
			seed: func(p *types.Project) {
				p.SandboxNetworkAllowlist = []types.SandboxNetworkRule{"example.com", "10.0.0.0/8"}
			},
			want: func(t *testing.T, p *types.Project) {
				if len(p.SandboxNetworkAllowlist) != 2 || p.SandboxNetworkAllowlist[0] != "example.com" || p.SandboxNetworkAllowlist[1] != "10.0.0.0/8" {
					t.Errorf("SandboxNetworkAllowlist = %v, want the seeded pair", p.SandboxNetworkAllowlist)
				}
			},
			writes: []struct {
				apply func(*Store) error
				want  func(*testing.T, *types.Project)
			}{
				{
					apply: func(s *Store) error {
						return s.UpdateProjectSandboxNetworkAllowlist("proj-col", []types.SandboxNetworkRule{"api.example.com:443"})
					},
					want: func(t *testing.T, p *types.Project) {
						if len(p.SandboxNetworkAllowlist) != 1 || p.SandboxNetworkAllowlist[0] != "api.example.com:443" {
							t.Errorf("SandboxNetworkAllowlist = %v, want the single rule the write stored", p.SandboxNetworkAllowlist)
						}
					},
				},
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxNetworkAllowlist("proj-col", nil) },
					want: func(t *testing.T, p *types.Project) {
						if len(p.SandboxNetworkAllowlist) != 0 {
							t.Errorf("SandboxNetworkAllowlist = %v after the clear, want none", p.SandboxNetworkAllowlist)
						}
					},
				},
			},
		},
		{
			name: "sandbox_mounts",
			bare: func(t *testing.T, p *types.Project) {
				if len(p.SandboxMounts) != 0 {
					t.Errorf("SandboxMounts = %+v on a project created without any", p.SandboxMounts)
				}
			},
			seed: func(p *types.Project) {
				p.SandboxMounts = []types.SandboxMount{
					{HostPath: "/data/cache", ContainerPath: "/mnt/cache", Mode: "rw"},
					{HostPath: "/etc/config", ContainerPath: "/etc/config", Mode: "ro"},
				}
			},
			want: func(t *testing.T, p *types.Project) {
				if len(p.SandboxMounts) != 2 {
					t.Fatalf("SandboxMounts = %+v, want the two it was created with", p.SandboxMounts)
				}
				if p.SandboxMounts[0] != (types.SandboxMount{HostPath: "/data/cache", ContainerPath: "/mnt/cache", Mode: "rw"}) {
					t.Errorf("mount 0 = %+v, want /data/cache to /mnt/cache rw", p.SandboxMounts[0])
				}
				if p.SandboxMounts[1] != (types.SandboxMount{HostPath: "/etc/config", ContainerPath: "/etc/config", Mode: "ro"}) {
					t.Errorf("mount 1 = %+v, want the read-only one it was created with", p.SandboxMounts[1])
				}
			},
			writes: []struct {
				apply func(*Store) error
				want  func(*testing.T, *types.Project)
			}{
				{
					apply: func(s *Store) error {
						return s.UpdateProjectSandboxMounts("proj-col", []types.SandboxMount{
							{HostPath: "/logs", ContainerPath: "/var/log/app", Mode: "rw"},
						})
					},
					want: func(t *testing.T, p *types.Project) {
						if len(p.SandboxMounts) != 1 || p.SandboxMounts[0].HostPath != "/logs" {
							t.Errorf("SandboxMounts = %+v, want the one /logs row the write stored", p.SandboxMounts)
						}
					},
				},
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxMounts("proj-col", nil) },
					want: func(t *testing.T, p *types.Project) {
						if len(p.SandboxMounts) != 0 {
							t.Errorf("SandboxMounts = %+v after the clear, want none", p.SandboxMounts)
						}
					},
				},
			},
		},
		{
			name: "sandbox_envs",
			bare: func(t *testing.T, p *types.Project) {
				if len(p.SandboxEnvs) != 0 {
					t.Errorf("SandboxEnvs = %+v on a project created without any", p.SandboxEnvs)
				}
			},
			seed: func(p *types.Project) {
				p.SandboxEnvs = []types.SandboxEnv{
					{Key: "DATABASE_URL", Value: "postgres://localhost/db"},
					{Key: "API_KEY", Value: "secret123"},
					{Key: "EMPTY_VAR", Value: ""},
				}
			},
			want: func(t *testing.T, p *types.Project) {
				if len(p.SandboxEnvs) != 3 {
					t.Fatalf("SandboxEnvs = %+v, want the three it was created with", p.SandboxEnvs)
				}
				if p.SandboxEnvs[0] != (types.SandboxEnv{Key: "DATABASE_URL", Value: "postgres://localhost/db"}) {
					t.Errorf("env 0 = %+v, want DATABASE_URL with its value", p.SandboxEnvs[0])
				}
				// An empty value is what the container is told to unset, so it is not the same as no row.
				if p.SandboxEnvs[2] != (types.SandboxEnv{Key: "EMPTY_VAR", Value: ""}) {
					t.Errorf("env 2 = %+v, want EMPTY_VAR with its empty value", p.SandboxEnvs[2])
				}
			},
			writes: []struct {
				apply func(*Store) error
				want  func(*testing.T, *types.Project)
			}{
				{
					apply: func(s *Store) error {
						return s.UpdateProjectSandboxEnvs("proj-col", []types.SandboxEnv{{Key: "NEW_VAR", Value: "new_value"}})
					},
					want: func(t *testing.T, p *types.Project) {
						if len(p.SandboxEnvs) != 1 || p.SandboxEnvs[0].Key != "NEW_VAR" {
							t.Errorf("SandboxEnvs = %+v, want the one NEW_VAR row the write stored", p.SandboxEnvs)
						}
					},
				},
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxEnvs("proj-col", nil) },
					want: func(t *testing.T, p *types.Project) {
						if len(p.SandboxEnvs) != 0 {
							t.Errorf("SandboxEnvs = %+v after the clear, want none", p.SandboxEnvs)
						}
					},
				},
			},
		},
		{
			name: "sandbox_capabilities",
			bare: func(t *testing.T, p *types.Project) {
				if len(p.SandboxCapabilities) != 0 {
					t.Errorf("SandboxCapabilities = %v on a project created without any", p.SandboxCapabilities)
				}
			},
			seed: func(p *types.Project) {
				p.SandboxCapabilities = []string{"CAP_CHOWN", "CAP_SETUID", "CAP_NET_RAW"}
			},
			want: func(t *testing.T, p *types.Project) {
				if len(p.SandboxCapabilities) != 3 || p.SandboxCapabilities[0] != "CAP_CHOWN" || p.SandboxCapabilities[2] != "CAP_NET_RAW" {
					t.Errorf("SandboxCapabilities = %v, want the three it was created with, in order", p.SandboxCapabilities)
				}
			},
			writes: []struct {
				apply func(*Store) error
				want  func(*testing.T, *types.Project)
			}{
				{
					apply: func(s *Store) error {
						return s.UpdateProjectSandboxCapabilities("proj-col", []string{"CAP_SYS_PTRACE"})
					},
					want: func(t *testing.T, p *types.Project) {
						if len(p.SandboxCapabilities) != 1 || p.SandboxCapabilities[0] != "CAP_SYS_PTRACE" {
							t.Errorf("SandboxCapabilities = %v, want the one capability the write stored", p.SandboxCapabilities)
						}
					},
				},
				{
					apply: func(s *Store) error { return s.UpdateProjectSandboxCapabilities("proj-col", nil) },
					want: func(t *testing.T, p *types.Project) {
						if len(p.SandboxCapabilities) != 0 {
							t.Errorf("SandboxCapabilities = %v after the clear, want none", p.SandboxCapabilities)
						}
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			if err := s.CreateProject(newProject("proj-bare", "bare", "/tmp/bare")); err != nil {
				t.Fatalf("create the bare project: %v", err)
			}
			if tc.bare != nil {
				checkProjectReads(t, s, "proj-bare", tc.bare)
			}

			p := newProject("proj-col", "col", "/tmp/col")
			if tc.seed != nil {
				tc.seed(p)
			}
			if err := s.CreateProject(p); err != nil {
				t.Fatalf("create the project: %v", err)
			}
			checkProjectReads(t, s, "proj-col", tc.want)

			for i, w := range tc.writes {
				if err := w.apply(s); err != nil {
					t.Fatalf("write %d: %v", i, err)
				}
				checkProjectReads(t, s, "proj-col", w.want)
			}
		})
	}
}
