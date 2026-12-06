package schema

import (
	"github.com/google/uuid"

	"entgo.io/ent"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// ContainerMetadata stores normalized control-plane state for one external container identity.
type ContainerMetadata struct {
	ent.Schema
}

func (ContainerMetadata) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("external_id").
			NotEmpty().
			Unique().
			Immutable(),
		field.String("state").
			Default("creating"),
		field.String("profile").
			NotEmpty(),
		field.String("image_version").
			NotEmpty(),
		field.String("provider_ref").
			Optional().
			Nillable(),
		field.Time("last_activity_at").
			Optional().
			Nillable(),
		field.Time("idle_stop_deadline_at").
			Optional().
			Nillable(),
		field.Time("retention_prune_deadline_at").
			Optional().
			Nillable(),
		field.Time("stopped_at").
			Optional().
			Nillable(),
		field.Int("prune_retry_count").
			Default(0),
		field.Time("next_prune_retry_at").
			Optional().
			Nillable(),
		field.String("last_prune_error").
			Optional().
			Nillable(),
		field.Bool("exec_in_progress").
			Default(false),
		// The registered image the container runs (policy images); empty on rows from before
		// images, which read as the default image. Last, so the generated runtime's field indexes
		// stay as they were.
		field.String("image_name").
			Optional().
			Immutable(),
		// "stop_only": stopped when idle, never pruned by the reconciler (no retention deadline,
		// never evicted for capacity); empty is the default lifecycle.
		field.String("lifecycle_policy").
			Optional().
			Immutable(),
		// "persistent": /workspace is a named volume that outlives the container (removed only by
		// a prune with purge); empty is the container's own layer.
		field.String("storage_policy").
			Optional().
			Immutable(),
		// A request image's reference (policy request_images): kept so a pruned container can be
		// recreated from it. Empty for registered images.
		field.String("image_ref").
			Optional().
			Immutable(),
		// egress_allowlist network: the hosts its proxy lets through.
		field.JSON("egress_allowlist", []string{}).
			Optional().
			Immutable(),
		// The image's digest (repo@sha256:…) the container was created from, when Docker knows it.
		field.String("image_digest").
			Optional(),
	}
}

func (ContainerMetadata) Mixin() []ent.Mixin {
	return []ent.Mixin{
		TimeMixin{},
	}
}

func (ContainerMetadata) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("external_id").Unique(),
		index.Fields("state"),
		index.Fields("exec_in_progress"),
		index.Fields("last_activity_at"),
		index.Fields("idle_stop_deadline_at"),
		index.Fields("retention_prune_deadline_at"),
		index.Fields("next_prune_retry_at"),
		index.Fields("state", "last_activity_at"),
		index.Fields("state", "exec_in_progress"),
		index.Fields("state", "idle_stop_deadline_at"),
		index.Fields("state", "retention_prune_deadline_at"),
		index.Fields("state", "next_prune_retry_at"),
		index.Fields("provider_ref"),
	}
}

func (ContainerMetadata) Annotations() []schema.Annotation {
	return nil
}
