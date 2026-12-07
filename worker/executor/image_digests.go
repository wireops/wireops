package executor

import (
	"context"
	"sort"
	"strings"
	"time"

	dockerclient "github.com/moby/moby/client"

	"github.com/wireops/wireops/internal/compose"
	"github.com/wireops/wireops/internal/protocol"
)

const imageDigestInspectionTimeout = 5 * time.Second

type imageDigestInspector interface {
	ContainerInspect(context.Context, string, dockerclient.ContainerInspectOptions) (dockerclient.ContainerInspectResult, error)
	ImageInspect(context.Context, string, ...dockerclient.ImageInspectOption) (dockerclient.ImageInspectResult, error)
}

func observeStackImageDigests(ctx context.Context, client imageDigestInspector, cmd protocol.GetStatusCommand, statuses []compose.ServiceStatus) *protocol.ImageDigestObservation {
	at := time.Now().UTC()
	observation := &protocol.ImageDigestObservation{ObservedAt: &at}
	byService := make(map[string][]protocol.ContainerImageEvidence, len(cmd.ImageDigestServices))
	for _, name := range cmd.ImageDigestServices {
		byService[name] = nil
	}

	type inspection struct {
		digests []string
		reason  string
	}
	images := make(map[string]inspection)
	for _, status := range statuses {
		records, expected := byService[status.ServiceName]
		if !expected {
			continue
		}
		evidence := protocol.ContainerImageEvidence{ContainerID: status.ContainerID}
		result, err := client.ContainerInspect(ctx, status.ContainerID, dockerclient.ContainerInspectOptions{})
		container := result.Container
		switch {
		case err != nil || container.Config == nil:
			evidence.Reason = "Container inspection was unavailable."
		case container.Config.Labels["dev.wireops.stack_id"] != cmd.StackID ||
			container.Config.Labels["com.docker.compose.project"] != cmd.ProjectName ||
			container.Config.Labels["com.docker.compose.service"] != status.ServiceName ||
			strings.EqualFold(container.Config.Labels["com.docker.compose.oneoff"], "true"):
			continue
		default:
			evidence.ImageRef = container.Config.Image
			evidence.ImageID = container.Image
			if container.Image == "" {
				evidence.Reason = "The container did not report an image ID."
				break
			}
			cached, exists := images[container.Image]
			if !exists {
				image, err := client.ImageInspect(ctx, container.Image)
				switch {
				case err != nil:
					cached.reason = "Local image inspection failed."
				case len(image.RepoDigests) == 0:
					cached.reason = "Docker has no repository digests for this image."
				default:
					cached.digests = image.RepoDigests
				}
				images[container.Image] = cached
			}
			evidence.RepoDigests = cached.digests
			evidence.Reason = cached.reason
		}
		byService[status.ServiceName] = append(records, evidence)
	}

	available, missing := 0, 0
	for _, service := range cmd.ImageDigestServices {
		evidence := protocol.ServiceImageEvidence{Service: service, Images: byService[service]}
		sort.Slice(evidence.Images, func(i, j int) bool {
			return evidence.Images[i].ContainerID < evidence.Images[j].ContainerID
		})
		if len(evidence.Images) == 0 {
			evidence.Reason = "No container was observed for the service."
			missing++
		}
		for _, instance := range evidence.Images {
			if instance.Reason != "" {
				missing++
			} else {
				available++
			}
		}
		observation.Services = append(observation.Services, evidence)
	}
	switch {
	case available == 0:
		observation.State = "unavailable"
		observation.Reason = "No repository digest was available for the deployed services."
	case missing > 0:
		observation.State = "partial"
		observation.Reason = "Repository digests were unavailable for some deployed services or containers."
	default:
		observation.State = "observed"
	}
	return observation
}
