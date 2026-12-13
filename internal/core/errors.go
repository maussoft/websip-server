package core

// protocolError is one the client is told about: a code for the program and a
// sentence for the person. PROTOCOL.md has the list.
type protocolError struct {
	code, text string
	// with is what else the client has to know.
	with map[string]any
}

func (e *protocolError) Error() string { return e.text }

// plus is the same error with something more to tell.
func (e *protocolError) plus(key string, value any) *protocolError {
	return &protocolError{e.code, e.text, map[string]any{key: value}}
}

func newError(code, text string) *protocolError { return &protocolError{code: code, text: text} }

var (
	errLogin     = newError("login", "that number and key do not belong together")
	errCode      = newError("code", "that is not the code we sent, or it is no longer valid")
	errMail      = newError("mail", "the mail could not be sent")
	errTaken     = newError("taken", "that email address has a number of its own")
	errElsewhere = newError("elsewhere", "this account is in use on another device")
	errLimit     = newError("limit", "that was too often or too many, try again later")
	errFull      = newError("full", "this server has no room for another account")
	errNumber    = newError("number", "there is no such number")
	errBusy      = newError("busy", "you are in a call already")
	errNoCall    = newError("no-call", "that call is over")
	errNoLine    = newError("no-line", "there is no outside line, or it is not connected")
	errAway      = newError("away", "they are not here now, and the file is with them")
	errNoFile    = newError("no-file", "that file is no longer on offer")
	errTooLarge  = newError("too-large", "that file is too large for this server")
	errInvalid   = newError("invalid", "that is not something this server understands")
	errFailed    = newError("failed", "something went wrong on the server")
)
