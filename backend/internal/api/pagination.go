package api

import "github.com/gofiber/fiber/v2"

// paginate clamps the limit/offset query parameters and returns the requested
// window of items. List endpoints share it so the bounds live in one place.
func paginate[T any](c *fiber.Ctx, items []T) []T {
	limit := min(max(c.QueryInt("limit", 100), 1), 500)
	offset := max(c.QueryInt("offset", 0), 0)
	if offset > len(items) {
		offset = len(items)
	}
	return items[offset:min(offset+limit, len(items))]
}
