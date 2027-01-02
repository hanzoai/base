// Package community is the Developer Community Forum as a Base module:
//
//	community_categories   forum categories and subcategories
//	community_tags         cross-cutting topic tags
//	community_topics       discussion threads with counts and participants
//	community_posts        replies linked to a topic
//	community_votes        per-user votes on topics and posts
//
// Read rules are public (""), while create, update, and delete require an
// authenticated Hanzo IAM principal (@request.auth.id != "").
//
// Blank-import the package to offer the module; install it with
// POST /v1/modules/community.
package community

import (
	_ "embed"
	"encoding/json"

	"hanzo.ai/base/modules"
)

// Name is the module's name.
const Name = "community"

//go:embed community.json
var document []byte

func init() {
	var collections []map[string]any
	if err := json.Unmarshal(document, &collections); err != nil {
		panic("community: community.json does not decode: " + err.Error())
	}

	modules.Register(modules.Module{
		Name:        Name,
		Title:       "Community",
		Description: "Developer community forum categories, tags, topics, posts, and votes with public read and IAM-authenticated writes.",
		Collections: collections,
	})
}
