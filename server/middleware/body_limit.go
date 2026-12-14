package middleware

import (
	io "io"
	strings "strings"

	fiber "github.com/gofiber/fiber/v3"

	config "zoterowebdav/server/config"
)

// BodyLimit holds every request to server.body_limit_bytes except those to
// the paths in larger, which may send up to their own limit, and the import
// of an account transfer bundle, which streams its body under
// transfer.max_bytes instead (AUTH-83). Fiber's own BodyLimit is one number
// for the whole app, so main.go sets it to the largest of these and this puts
// the rest back.
//
// The server streams request bodies (fiber.Config.StreamRequestBody) so the
// transfer import can read one past the limit as it arrives. A body over the
// limit then reaches the handler unread, so the limit every other route
// relies on is held here: a body that says its size is refused on that
// alone, and a chunked one is read up to the limit and no further.
func BodyLimit( settings *config.Holder , larger map[string]int ) ( handler fiber.Handler ) {
	tooLarge := func( c fiber.Ctx ) error {
		return c.Status( fiber.StatusRequestEntityTooLarge ).JSON( fiber.Map{ "error": "request body too large" } )
	}
	handler = func( c fiber.Ctx ) ( err error ) {
		if streamedBody( c.Method() , normalisedPath( c.Path() ) ) {
			err = c.Next()
			return
		}
		limit := settings.Get().BodyLimit
		if own , ok := larger[ c.Path() ]; ok && c.Method() == fiber.MethodPost { limit = max( limit , own ) }
		request := c.Request()
		length := request.Header.ContentLength()
		if length > limit {
			err = tooLarge( c )
			return
		}
		if stream := request.BodyStream(); stream != nil && length < 0 {
			body , read_err := io.ReadAll( io.LimitReader( stream , int64( limit ) + 1 ) )
			if read_err != nil {
				err = fiber.ErrBadRequest
				return
			}
			if len( body ) > limit {
				err = tooLarge( c )
				return
			}
			request.SetBody( body )
		} else if len( request.Body() ) > limit {
			err = tooLarge( c )
			return
		}
		err = c.Next()
		return
	}
	return
}

// streamedBody is exactly POST /api/admin/users/<id>/import: the one route
// that reads its own body, as a stream (routes/transfer.go).
func streamedBody( method string , normalised string ) ( result bool ) {
	parts := strings.Split( normalised , "/" )
	result = method == fiber.MethodPost && len( parts ) == 6 && parts[ 1 ] == "api" && parts[ 2 ] == "admin" && parts[ 3 ] == "users" && parts[ 5 ] == "import"
	return
}
