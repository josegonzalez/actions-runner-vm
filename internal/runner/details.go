package runner

import (
	"encoding/json"
	"regexp"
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

// publicRemotes are remotes that LXD knows without any configuration. Incus only
// knows the first one.
var publicRemotes = []string{"images", "ubuntu", "ubuntu-daily", "ubuntu-minimal", "ubuntu-minimal-daily"}

// maxShownImage is longer than the names of images are, also with a digest.
const maxShownImage = 255

// showable matches images without spaces and line breaks. An @ can only come before
// a digest, since it could be an address with a user otherwise.
var showable = regexp.MustCompile(`^[A-Za-z0-9._/:+-]+(@sha256:[A-Za-z0-9]+)?$`)

// shownImage returns an image without the host that it comes from. It is empty for
// a file, for a backend that is not known here, and for anything that does not look
// like an image.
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
		// The registry can be a proxy for another one, whose name comes next
		if i := strings.LastIndex(image, "/"); i >= 0 && strings.ContainsAny(image[:i], ".:") {
			return ""
		}
	case types.BackendIncusVM, types.BackendIncusContainer, types.BackendLXD:
		remote, name, found := strings.Cut(image, ":")
		if found && !slices.Contains(publicRemotes, remote) {
			image = name
		}
	default:
		return ""
	}
	if isFile(image) || len(image) > maxShownImage || !showable.MatchString(image) {
		return ""
	}
	return image
}

func isFile(image string) bool {
	return image != "" && strings.ContainsRune("/.~", rune(image[0])) || strings.HasSuffix(image, ".ext4")
}
