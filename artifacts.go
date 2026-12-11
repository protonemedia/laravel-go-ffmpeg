package ffmpeg

import (
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"

	"encoding/json/jsontext"
	json "encoding/json/v2"
)

// ArtifactRole says what a published file is used for.
type ArtifactRole string

// The roles of published files. The values match Laravel Rust's stored inventories.
const (
	// RoleOutput is a published file without a more specific role, such as a single-file output.
	RoleOutput ArtifactRole = "Output"
	// RoleMasterPlaylist is an HLS master playlist, the entry playlist that lists variants.
	RoleMasterPlaylist ArtifactRole = "MasterPlaylist"
	// RolePlaylist is an HLS media playlist, or an entry playlist without variants.
	RolePlaylist ArtifactRole = "Playlist"
	// RoleSegment is a media segment listed after #EXTINF, such as a .ts or .m4s file.
	RoleSegment ArtifactRole = "Segment"
	// RoleInitialization is an initialization section referenced by #EXT-X-MAP.
	RoleInitialization ArtifactRole = "Initialization"
	// RoleKey is an encryption key referenced by #EXT-X-KEY.
	RoleKey ArtifactRole = "Key"
)

// HLSGroupKind says whether an [HLSGroup] is a variant, an audio rendition or a subtitle rendition.
type HLSGroupKind string

// The kinds of HLS group.
const (
	// GroupVariant is a variant stream.
	GroupVariant HLSGroupKind = "Variant"
	// GroupAudio is an alternate audio rendition.
	GroupAudio HLSGroupKind = "Audio"
	// GroupSubtitles is an alternate subtitle rendition.
	GroupSubtitles HLSGroupKind = "Subtitles"
)

// HLSGroup is an HLS variant or alternate rendition that a published file belongs to.
type HLSGroup struct {
	// Kind says what the group is.
	Kind HLSGroupKind
	// Group is the rendition's GROUP-ID, or a variant's name: its STABLE-VARIANT-ID or the
	// file stem of its playlist.
	Group string
	// Name is a rendition's display NAME. Variants have none.
	Name string
}

// VariantGroup returns the group of the variant with this name.
func VariantGroup(name string) HLSGroup { return HLSGroup{Kind: GroupVariant, Group: name} }

// String describes the group, as in error messages.
func (g HLSGroup) String() string {
	if g.Kind == GroupVariant {
		return fmt.Sprintf("Variant(%q)", g.Group)
	}
	return fmt.Sprintf("%s { group: %q, name: %q }", g.Kind, g.Group, g.Name)
}

// MarshalJSON writes the group as Laravel Rust does: {"Variant":"720p"}, or
// {"Audio":{"group":"sound","name":"English"}}.
func (g HLSGroup) MarshalJSON() ([]byte, error) {
	if g.Kind == GroupVariant {
		return json.Marshal(map[string]string{"Variant": g.Group})
	}
	return json.Marshal(map[string]any{string(g.Kind): struct {
		Group string `json:"group"`
		Name  string `json:"name"`
	}{g.Group, g.Name}})
}

// UnmarshalJSON reads the form MarshalJSON writes.
func (g *HLSGroup) UnmarshalJSON(data []byte) error {
	var raw map[string]jsontext.Value
	if err := json.Unmarshal(data, &raw); err != nil || len(raw) != 1 {
		return errors.New("an HLS group has exactly one kind")
	}
	for kind, value := range raw {
		switch HLSGroupKind(kind) {
		case GroupVariant:
			*g = HLSGroup{Kind: GroupVariant}
			return json.Unmarshal(value, &g.Group)
		case GroupAudio, GroupSubtitles:
			var r struct {
				Group string `json:"group"`
				Name  string `json:"name"`
			}
			if err := json.Unmarshal(value, &r, json.RejectUnknownMembers(true)); err != nil {
				return err
			}
			*g = HLSGroup{Kind: HLSGroupKind(kind), Group: r.Group, Name: r.Name}
			return nil
		}
		return fmt.Errorf("unknown HLS group %q", kind)
	}
	return nil
}

// Artifact is the metadata of one published file, recorded at publication. P is the file's
// location: a local path, or a [DiskPath].
type Artifact[P any] struct {
	// Path is the location of the file.
	Path P `json:"path"`
	// Bytes is the size of the file.
	Bytes uint64 `json:"bytes"`
	// Role says what the file is used for.
	Role ArtifactRole `json:"role"`
	// Owned is true when this publication created the file and may delete it. Borrowed
	// files, such as the sources of a merged presentation, are false.
	Owned bool `json:"owned"`
	// Groups lists the renditions and variants containing this file. Shared encryption keys
	// belong to the root.
	Groups []HLSGroup `json:"groups"`
}

// ArtifactInventory lists the files of a published export or presentation, with their sizes,
// roles, ownership and HLS groups. It encodes as a JSON array.
type ArtifactInventory[P any] []Artifact[P]

// Files returns every recorded file.
func (inv ArtifactInventory[P]) Files() []Artifact[P] { return inv }

// IsEmpty reports whether no files were recorded, as for a local export that isn't HLS.
func (inv ArtifactInventory[P]) IsEmpty() bool { return len(inv) == 0 }

// Keys returns the encryption keys. Keys are shared by the presentation and belong to no group.
func (inv ArtifactInventory[P]) Keys() iter.Seq[Artifact[P]] {
	return func(yield func(Artifact[P]) bool) {
		for _, file := range inv {
			if file.Role == RoleKey && !yield(file) {
				return
			}
		}
	}
}

// Variant returns the files of the variant with this name. It fails with ErrInvalid when no
// file belongs to it.
func (inv ArtifactInventory[P]) Variant(name string) (HLSGroupFiles[P], error) {
	return inv.group(VariantGroup(name))
}

// AudioRendition returns the files of the audio rendition with this group ID and display
// name. It fails with ErrInvalid when no file belongs to it.
func (inv ArtifactInventory[P]) AudioRendition(group, name string) (HLSGroupFiles[P], error) {
	return inv.group(HLSGroup{Kind: GroupAudio, Group: group, Name: name})
}

// SubtitleRendition returns the files of the subtitle rendition with this group ID and
// display name. It fails with ErrInvalid when no file belongs to it.
func (inv ArtifactInventory[P]) SubtitleRendition(group, name string) (HLSGroupFiles[P], error) {
	return inv.group(HLSGroup{Kind: GroupSubtitles, Group: group, Name: name})
}

func (inv ArtifactInventory[P]) group(group HLSGroup) (HLSGroupFiles[P], error) {
	for _, file := range inv {
		for _, g := range file.Groups {
			if g == group {
				return HLSGroupFiles[P]{inventory: inv, group: group}, nil
			}
		}
	}
	return HLSGroupFiles[P]{}, Invalidf("Unknown HLS group: %s", group)
}

// HLSGroupFiles is a view of a single encoded track. Shared keys stay on the root inventory.
type HLSGroupFiles[P any] struct {
	inventory ArtifactInventory[P]
	group     HLSGroup
}

// Files returns the playlists, segments and initialization files of this group.
func (g HLSGroupFiles[P]) Files() iter.Seq[Artifact[P]] {
	return func(yield func(Artifact[P]) bool) {
		for _, file := range g.inventory {
			for _, group := range file.Groups {
				if group == g.group {
					if !yield(file) {
						return
					}
					break
				}
			}
		}
	}
}

// Segments returns this group's media segments.
func (g HLSGroupFiles[P]) Segments() iter.Seq[Artifact[P]] {
	return func(yield func(Artifact[P]) bool) {
		for file := range g.Files() {
			if file.Role == RoleSegment && !yield(file) {
				return
			}
		}
	}
}

// Playlist returns this group's first media playlist.
func (g HLSGroupFiles[P]) Playlist() (Artifact[P], bool) {
	for file := range g.Files() {
		if file.Role == RolePlaylist {
			return file, true
		}
	}
	return Artifact[P]{}, false
}

// DeleteOwned removes the local files this publication owns. Files already removed are allowed.
func DeleteOwned(inv ArtifactInventory[string]) error {
	for _, file := range inv {
		if !file.Owned {
			continue
		}
		if err := os.Remove(file.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return ioError(err)
		}
	}
	return nil
}
