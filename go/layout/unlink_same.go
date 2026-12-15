package layout

import "errors"

// ErrChanged reports that a name no longer leads to the file a caller holds.
var ErrChanged = errors.New("the name leads to another file")
