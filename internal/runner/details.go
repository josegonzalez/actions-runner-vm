package runner

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// setupInfo returns the content of the file .setup_info. GitHub's runner prints it
// in the log of its job, which can be public. It must therefore not have anything
// that names a host or a backend.
func setupInfo(pool string, backend types.BackendType, image string) string {
	detail := "Pool: " + pool
	if shown := shownImage(backend, image); shown != "" {
		detail += "\nImage: " + shown
	}
	data, _ := json.Marshal([]map[string]string{{"group": "arvm", "detail": detail}})
	return string(data)
}

// publicRemotes are remotes that Incus and LXD know without any configuration.
var publicRemotes = []string{"images", "ubuntu", "ubuntu-daily"}

// shownImage returns an image without the host that it comes from. It is empty for
// a file, and for a backend that is not known here.
func shownImage(backend types.BackendType, image string) string {
	if isFile(image) {
		return ""
	}
	switch backend {
	case types.BackendOrbstack:
	case types.BackendDocker, types.BackendFirecracker:
		// Docker also takes a part with capital letters for a registry, since the
		// names of images have none
		registry, name, found := strings.Cut(image, "/")
		if found && (strings.ContainsAny(registry, ".:") || registry == "localhost" || registry != strings.ToLower(registry)) {
			image = name
		}
	case types.BackendIncusVM, types.BackendIncusContainer, types.BackendLXD:
		remote, name, found := strings.Cut(image, ":")
		if found && !slices.Contains(publicRemotes, remote) {
			image = name
		}
	default:
		return ""
	}
	if isFile(image) {
		return "" // It was an address
	}
	return image
}

func isFile(image string) bool {
	return image != "" && strings.ContainsRune("/.~", rune(image[0])) || strings.HasSuffix(image, ".ext4")
}
