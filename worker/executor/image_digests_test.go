package executor

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	dockerclient "github.com/moby/moby/client"

	"github.com/wireops/wireops/internal/compose"
	"github.com/wireops/wireops/internal/protocol"
)

type fakeImageDigestInspector struct {
	containers map[string]container.InspectResponse
	imageCalls []string
	digests    []string
}

func (f *fakeImageDigestInspector) ContainerInspect(_ context.Context, id string, _ dockerclient.ContainerInspectOptions) (dockerclient.ContainerInspectResult, error) {
	if result, exists := f.containers[id]; exists {
		return dockerclient.ContainerInspectResult{Container: result}, nil
	}
	return dockerclient.ContainerInspectResult{}, errors.New("container disappeared")
}

func (f *fakeImageDigestInspector) ImageInspect(_ context.Context, id string, _ ...dockerclient.ImageInspectOption) (dockerclient.ImageInspectResult, error) {
	f.imageCalls = append(f.imageCalls, id)
	if id != "sha256:web-config" {
		return dockerclient.ImageInspectResult{}, errors.New("image unavailable")
	}
	return dockerclient.ImageInspectResult{InspectResponse: image.InspectResponse{RepoDigests: f.digests}}, nil
}

func TestObserveStackImageDigestsUsesImageIDsAndPreservesEveryRepoDigest(t *testing.T) {
	containerAt := func(stack, service, ref, id string) container.InspectResponse {
		return container.InspectResponse{
			Image: id,
			Config: &container.Config{Image: ref, Labels: map[string]string{
				"dev.wireops.stack_id":       stack,
				"com.docker.compose.project": "project",
				"com.docker.compose.service": service,
			}},
		}
	}
	fake := &fakeImageDigestInspector{
		containers: map[string]container.InspectResponse{
			"web-1":   containerAt("stack", "web", "registry/app:current", "sha256:web-config"),
			"web-2":   containerAt("stack", "web", "registry/app:current", "sha256:web-config"),
			"db":      containerAt("stack", "db", "registry/db:latest", "sha256:db-config"),
			"foreign": containerAt("other", "web", "another/image:secret", "sha256:foreign"),
		},
		digests: []string{"registry/app@sha256:index", "mirror/app@sha256:second-index"},
	}
	cmd := protocol.GetStatusCommand{
		StackID: "stack", ProjectName: "project", ImageDigestServices: []string{"web", "db", "missing", "removed"},
	}
	out := observeStackImageDigests(t.Context(), fake, cmd, []compose.ServiceStatus{
		{ServiceName: "web", ContainerID: "web-2"},
		{ServiceName: "web", ContainerID: "web-1"},
		{ServiceName: "db", ContainerID: "db"},
		{ServiceName: "web", ContainerID: "foreign"},
		{ServiceName: "removed", ContainerID: "removed"},
	})
	if out.State != "partial" || out.ObservedAt == nil || out.ObservedAt.IsZero() || len(out.Services) != 4 {
		t.Fatalf("unexpected digest evidence: %+v", out)
	}
	web := out.Services[0].Images
	if len(web) != 2 || web[0].ContainerID != "web-1" || web[0].ImageRef != "registry/app:current" ||
		web[0].ImageID != "sha256:web-config" || !reflect.DeepEqual(web[0].RepoDigests, fake.digests) {
		t.Fatalf("web image evidence: %+v", web)
	}
	if len(out.Services[1].Images) != 1 || out.Services[1].Images[0].Reason == "" ||
		out.Services[2].Reason == "" || out.Services[3].Images[0].Reason == "" {
		t.Fatalf("missing inspection failure evidence: %+v", out.Services)
	}
	if !reflect.DeepEqual(fake.imageCalls, []string{"sha256:web-config", "sha256:db-config"}) {
		t.Fatalf("image lookup must use actual IDs and deduplicate replicas: %v", fake.imageCalls)
	}
}
