package server

import "testing"

func TestMatchRegistryCredentials(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name    string
		image   string
		address string
		wantErr bool
	}{
		{
			name:    "explicit HTTPS default port in credentials",
			image:   "registry.example/team/app",
			address: "https://Registry.Example:443",
		},
		{
			name:    "explicit HTTPS default port in image",
			image:   "registry.example:443/team/app",
			address: "registry.example",
		},
		{
			name:    "Docker Hub alias and implicit scheme",
			image:   "docker.io/library/alpine",
			address: "registry-1.docker.io:443",
		},
		{
			name:    "same nonstandard port",
			image:   "registry.example:5000/team/app",
			address: "https://registry.example:5000",
		},
		{
			name:    "Docker Hub aliases remain distinct on nonstandard ports",
			image:   "docker.io:5000/library/alpine",
			address: "https://registry-1.docker.io:5000",
			wantErr: true,
		},
		{
			name:    "different port",
			image:   "registry.example:5000/team/app",
			address: "https://registry.example:443",
			wantErr: true,
		},
		{
			name:    "default port applies to HTTPS",
			image:   "registry.example/team/app",
			address: "http://registry.example:443",
			wantErr: true,
		},
		{
			name:    "different host",
			image:   "registry.example/team/app",
			address: "https://another.example:443",
			wantErr: true,
		},
		{
			name:    "userinfo is malformed",
			image:   "registry.example/team/app",
			address: "https://user@registry.example:443",
			wantErr: true,
		},
		{
			name:    "empty port is malformed",
			image:   "registry.example/team/app",
			address: "https://registry.example:",
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if err := matchRegistryCredentials(tt.image, tt.address); (err != nil) != tt.wantErr {
				t.Errorf(
					"matchRegistryCredentials(%q, %q) = %v, want error %t",
					tt.image,
					tt.address,
					err,
					tt.wantErr,
				)
			}
		})
	}
}
