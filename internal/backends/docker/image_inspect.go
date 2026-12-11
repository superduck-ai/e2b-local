package dockerbackend

import (
	"context"
	"errors"
	"fmt"

	"github.com/distribution/reference"
	dockertypes "github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/errdefs"
)

type cachedImageInspect struct {
	ready chan struct{}
	ref   string
	image dockertypes.ImageInspect
	err   error
}

type sandboxImagePin struct {
	name      string // Original reference for sandbox labels.
	id        string // Immutable cache key.
	createRef string // Local image ID or an explicitly requested repository digest.
}

func (r *DockerRuntime) discoverSandboxImages(ctx context.Context) error {
	images, err := r.client.ImageList(ctx, image.ListOptions{})
	if err != nil {
		return fmt.Errorf("list local images for sandbox startup pins: %w", err)
	}
	pins := make(map[string]sandboxImagePin)
	for _, img := range images {
		for _, ref := range taggedImageRefs(img.RepoTags) {
			pin := sandboxImagePin{name: ref, id: img.ID, createRef: img.ID}
			pins[ref] = pin
			if tag, err := reference.ParseNormalizedNamed(ref); err == nil {
				pins[reference.FamiliarString(tag)] = pin
			}
		}
	}
	aliases := dockerTemplateAliases(dockerTemplatesFromImages(images))
	r.sandboxPinsMu.Lock()
	defer r.sandboxPinsMu.Unlock()
	if r.sandboxPins == nil {
		r.sandboxPins = make(map[string]sandboxImagePin)
	}
	for ref, pin := range pins {
		if _, exists := r.sandboxPins[ref]; !exists {
			r.sandboxPins[ref] = pin
		}
	}
	for alias, ref := range aliases {
		if _, exists := r.sandboxPins[alias]; !exists {
			r.sandboxPins[alias] = r.sandboxPins[ref]
		}
	}
	return nil
}

func (r *DockerRuntime) resolveSandboxImage(ctx context.Context, templateID string) (sandboxImagePin, dockertypes.ImageInspect, error) {
	pin, err := r.sandboxImagePin(ctx, templateID)
	if err != nil {
		return sandboxImagePin{}, dockertypes.ImageInspect{}, err
	}
	img, err := r.cachedImageInspect(ctx, pin.id, pin.createRef)
	return pin, img, err
}

func (r *DockerRuntime) sandboxImagePin(ctx context.Context, templateID string) (sandboxImagePin, error) {
	ref, err := reference.ParseAnyReference(templateID)
	if pinned, ok := ref.(reference.Digested); err == nil && ok && isDockerImageReference(templateID) {
		return sandboxImagePin{name: templateID, id: pinned.Digest().String(), createRef: templateID}, nil
	}
	key := templateID
	if tagged, ok := ref.(reference.NamedTagged); ok {
		key = reference.FamiliarString(tagged)
	}
	if pin, ok := r.lookupSandboxPin(key); ok {
		return pin, nil
	}

	// Newly pulled and newly built templates are admitted without moving existing pins.
	r.discoverPinsMu.Lock()
	defer r.discoverPinsMu.Unlock()
	if pin, ok := r.lookupSandboxPin(key); ok {
		return pin, nil
	}
	if err := r.discoverSandboxImages(ctx); err != nil {
		return sandboxImagePin{}, err
	}
	if pin, ok := r.lookupSandboxPin(key); ok {
		return pin, nil
	}
	if isDockerImageReference(templateID) {
		return sandboxImagePin{}, fmt.Errorf("docker image %q is not available locally; pull or build it before creating a sandbox", templateID)
	}
	return sandboxImagePin{}, fmt.Errorf("templateID must be a listed docker template or locally available docker image reference with tag or digest")
}

func (r *DockerRuntime) lookupSandboxPin(key string) (sandboxImagePin, bool) {
	r.sandboxPinsMu.RLock()
	defer r.sandboxPinsMu.RUnlock()
	pin, ok := r.sandboxPins[key]
	return pin, ok
}

func (r *DockerRuntime) cachedImageInspect(ctx context.Context, key, imageRef string) (dockertypes.ImageInspect, error) {
	for {
		if err := ctx.Err(); err != nil {
			return dockertypes.ImageInspect{}, err
		}
		r.imageInspectMu.Lock()
		entry := r.imageInspects[key]
		if entry == nil {
			entry = &cachedImageInspect{ready: make(chan struct{}), ref: imageRef}
			if r.imageInspects == nil {
				r.imageInspects = make(map[string]*cachedImageInspect)
			}
			r.imageInspects[key] = entry
			r.imageInspectMu.Unlock()

			entry.image, entry.err = r.inspectLocalImage(ctx, imageRef)
			r.imageInspectMu.Lock()
			if entry.err != nil {
				delete(r.imageInspects, key)
			}
			close(entry.ready)
			r.imageInspectMu.Unlock()
			return entry.image, entry.err
		}
		r.imageInspectMu.Unlock()

		select {
		case <-ctx.Done():
			return dockertypes.ImageInspect{}, ctx.Err()
		case <-entry.ready:
			// One caller's cancellation or missing repository must not fail another reference.
			if entry.err != nil && (entry.ref != imageRef || errors.Is(entry.err, context.Canceled) || errors.Is(entry.err, context.DeadlineExceeded)) {
				continue
			}
			return entry.image, entry.err
		}
	}
}

func (r *DockerRuntime) inspectLocalImage(ctx context.Context, ref string) (dockertypes.ImageInspect, error) {
	inspect, _, err := r.client.ImageInspectWithRaw(ctx, ref)
	if errdefs.IsNotFound(err) {
		return dockertypes.ImageInspect{}, fmt.Errorf("docker image %q is not available locally; pull or build it before creating a sandbox", ref)
	}
	if err != nil {
		return dockertypes.ImageInspect{}, fmt.Errorf("inspect docker image %q: %w", ref, err)
	}
	return inspect, nil
}
