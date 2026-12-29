package model

import "time"

// Reach is how far the input of a call travels. The values are in order: each is wider than the one before.
type Reach int

// The reaches. The zero value is not said.
const (
	ReachMachine Reach = iota + 1 // it stays on the machine of the driver
	ReachNetwork                  // it goes to another machine that the host's owner runs
	ReachHosted                   // it goes to a service that another party runs
)

// DataFlow says where the input goes. The driver has it from its settings, and checks what it can: [ReachMachine] only for a Unix
// socket or a loopback address. It cannot see what stands behind an address.
type DataFlow struct {
	Reach       Reach
	Destination string   // the host and port, or the hosted service and its Region or profile; no credential, path or query
	Regions     []string // every region where a hosted service may process the input, as the host states it; empty: not stated
}

// Engine is the model that answers, and the program that runs it.
type Engine struct {
	Name         string // the serving program or service
	Version      string // as it reports itself; a host's setting when it cannot say
	Model        string // the exact model, with its own version or digest
	Service      string // where it ran, as the host named it in the driver's settings, such as "local"
	Instructions string // the version of the instructions
	Generated    bool   // a model wrote the text
}

// Limits are the driver's settings, never above what the model takes. 0 means not set or not known.
type Limits struct {
	TextBytes      uint64 // instructions, text inputs and schema together
	Pictures       uint32 // pictures in one task
	PictureBytes   uint64 // one picture as it comes in
	PicturePixels  uint64 // width times height of one picture as it comes in
	SendPixelsSide uint32 // the longer side a picture is shrunk to before it leaves the driver
	OutputTokens   uint32 // the most a task may ask for
	ContextTokens  uint32 // input and output of the model together
	AnswerBytes    uint64 // the largest answer, at most [MaxAnswerBytes]
	WallMs         uint64 // the longest one call may take
	Concurrency    uint32 // calls at once
}

// Price is per million tokens, in millionths of the currency.
type Price struct {
	Currency               string // ISO 4217, such as "EUR"
	InputPerMillionMicros  uint64
	OutputPerMillionMicros uint64
}

// Usage is what the service counted. A nil count is not known.
type Usage struct {
	InputTokens     *uint64 // all input, cached input included
	OutputTokens    *uint64 // all output, thinking included
	ReasoningTokens *uint64 // the part of OutputTokens spent on thinking
	CostMicros      *uint64 // from the tokens and [Price]: an estimate, not the bill
	Currency        string
}

// Shrunk says that one picture was made smaller.
type Shrunk struct {
	Input                 int // the index in Task.Inputs, from 0
	Width, Height         uint32
	SentWidth, SentHeight uint32
}

// Task is the whole question but the bytes of its pictures. A driver makes it from the call of its port.
type Task struct {
	// Instructions are the driver's own words to the model. They never hold text of a file or a picture. Empty: no system message.
	Instructions string
	// Version names the instructions; required; kept with every answer. At most 256 bytes, no control character.
	Version string
	// Inputs are the material, in order; it is sent apart from the instructions. At least one.
	Inputs []Input
	// Schema is a JSON Schema document ([ParseSchema]). Empty: the answer is free text.
	Schema          string
	MaxOutputTokens uint32 // required; thinking tokens count
	// EndLoops asks the client to end an answer that only repeats itself, and to give back what came before ([Result.Looped]). The
	// answer then comes in pieces. It is for free text: with a Schema it does nothing.
	EndLoops bool
	// AllowedReach is required: the widest reach the host allows for this input.
	AllowedReach Reach
	// PictureSide is the longest side a picture of this task may have when it leaves the driver. 0: [Limits.SendPixelsSide].
	PictureSide uint32
	// AllowedRegions, when not empty, is every region a hosted driver may use.
	AllowedRegions []string
}

// Input is one piece of material: a text, or a picture when Picture is set. It is data, whatever it says.
type Input struct {
	Text    string
	Picture *PictureInput
}

// PictureInput announces one picture. It holds no name, path or address: a driver fetches nothing.
type PictureInput struct {
	Size      uint64 // the number of its bytes among the chunks
	MediaType string // what the host believes it is; the driver checks the bytes
}

// Result is one answer. Its text is never empty.
type Result struct {
	Text string // free text, or one JSON value checked against Task.Schema; cleaned ([Clean])
	Cut  bool   // the token limit ended the text; never set with a schema
	// Looped says that the model repeated itself until it was stopped or reached its token limit. Text is what came before, with the
	// first of the repeats when that holds a letter or a digit, and may be empty. Only with [Task.EndLoops]; Cut is then not set.
	Looped bool
	Engine Engine
	Build  string
	Usage  Usage
	Shrunk []Shrunk
}

// Attempt is what a refusal says when the request left the driver for the model. A host counts it against its money limit also
// when the usage is empty: that means not known.
type Attempt struct {
	Engine     Engine
	Build      string
	Usage      Usage
	RetryAfter time.Duration // with quota, when the service says; else 0
	// Status is the HTTP status of a service that refused the request, and 0 for any other failure. A driver that asks in pieces
	// tells by it the piece that the server does not take.
	Status int
}
