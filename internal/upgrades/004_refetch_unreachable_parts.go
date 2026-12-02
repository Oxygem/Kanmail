package upgrades

import (
	"context"

	"github.com/oxygem/kanmail/internal/caches"
	"github.com/oxygem/kanmail/internal/types"
)

// refetchUnreachableParts drops cached emails that come out differently now
// that a message without a body of its own shows what it does carry, and parts
// sent without a filename are given one to be listed under: those with no body
// part and those with a part that would now be named.
func refetchUnreachableParts(ctx context.Context, c *caches.Caches) error {
	return dropCachedEmails(ctx, c, "unreachable parts", func(email *types.Email) bool {
		if email.PartText == nil && email.PartHTML == nil {
			return true
		}
		for _, part := range email.Parts {
			if part.Description == "" && types.GeneratedPartName(part.Type) != "" {
				return true
			}
		}
		return false
	})
}
