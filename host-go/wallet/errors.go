package wallet

// The errors @bsv/sdk 2.8.6 throws on the paths the wallet wire takes, and how the processor turns
// one into an error frame (WalletWireProcessor.js:1809-1844): its code byte is the error's numeric
// `code` when that is a wallet error code (2-8, walletErrors.unsupportedAction … abortRefused),
// otherwise 1 (unknownError); its message is the error's message.

import "fmt"

// Wallet error codes (WalletError.js walletErrors).
const (
	codeUnknown           = 1
	codeUnsupportedAction = 2
	codeInvalidParameter  = 6
	codeAbortRefused      = 8
)

// jsErr is an error the Node host's wallet answers with: the text JavaScript would carry in
// `message`, and the numeric `code` (0 for a plain Error).
type jsErr struct {
	Code    int
	Message string
	// explicit: a WalletError or a WERR_* (isError, name WERR_…) with a code 2-8 — one the processor's
	// #invokeWallet passes through instead of replacing with "Wallet operation failed".
	explicit bool
}

func (e *jsErr) Error() string { return e.Message }

// jsError is a plain JavaScript Error (or TypeError / RangeError): no numeric code.
func jsError(msg string) *jsErr { return &jsErr{Message: msg} }

func jsErrorf(format string, a ...any) *jsErr { return jsError(fmt.Sprintf(format, a...)) }

// werrInvalid is WERR_INVALID_PARAMETER(parameter, mustBe): "The <parameter> parameter must be
// <mustBe>", code 6 (WERR_INVALID_PARAMETER.js).
func werrInvalid(parameter, mustBe string) *jsErr {
	return &jsErr{Code: codeInvalidParameter, Message: "The " + parameter + " parameter must be " + mustBe, explicit: true}
}

// walletFailed is #invokeWallet's replacement for any error a wallet throws that is not an explicit
// wallet error: WalletError('Wallet operation failed', unknownError).
var walletFailed = &jsErr{Code: codeUnknown, Message: "Wallet operation failed", explicit: true}

// asJS is err as the processor sees it: an *jsErr as it is, anything else a plain Error.
func asJS(err error) *jsErr {
	if e, ok := err.(*jsErr); ok {
		return e
	}
	return jsError(err.Error())
}

// frameCode is the processor's code byte for err.
func frameCode(e *jsErr) byte {
	if e.Code >= codeUnsupportedAction && e.Code <= codeAbortRefused {
		return byte(e.Code)
	}
	return codeUnknown
}

// throw / catch: the processor's parse and validation steps are written straight-line, as the
// JavaScript is; a step that throws panics with an *jsErr, recovered once at the top of Wire.
type thrown struct{ err *jsErr }

func throw(e *jsErr) { panic(thrown{e}) }

func throwf(format string, a ...any) { throw(jsErrorf(format, a...)) }
