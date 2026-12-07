package protocol

import "time"

type ImageDigestObservation struct {
	State      string                 `json:"state"`
	Reason     string                 `json:"reason,omitempty"`
	ObservedAt *time.Time             `json:"observed_at"`
	Services   []ServiceImageEvidence `json:"services,omitempty"`
}

type ServiceImageEvidence struct {
	Service string                   `json:"service"`
	Images  []ContainerImageEvidence `json:"images,omitempty"`
	Reason  string                   `json:"reason,omitempty"`
}

type ContainerImageEvidence struct {
	ContainerID string   `json:"container_id"`
	ImageRef    string   `json:"image_ref,omitempty"`
	ImageID     string   `json:"image_id,omitempty"`
	RepoDigests []string `json:"repo_digests,omitempty"`
	Reason      string   `json:"reason,omitempty"`
}
