// Package value is fleetrd's value model: the types and values that flow
// between the engine and providers, through plans and into the audit trail.
//
// # Types
//
// A Type is string, number, bool, list(T), set(T), map(T), an object type
// with named attributes, or dynamic, which accepts any type. Numbers are
// exact decimals of arbitrary precision. Types serialize as JSON:
// "string", "number", "bool", "dynamic", ["list", T], ["set", T],
// ["map", T] and ["object", {"name": T, ...}].
//
// # Values
//
// Every Value is known, null or unknown. Unknown values stand for results
// that won't exist until apply, such as an ID the cloud assigns; plans show
// them as "known after apply". Any value can carry a sensitive mark, which
// survives encoding, plans and diffs so that the value is always redacted
// when shown or recorded. Values are immutable.
//
// # Encoding
//
// Marshal and Unmarshal implement fleetrd's wire format: MessagePack,
// decoded against an expected type.
//
//   - null is nil.
//   - Unknown is extension type 0 with an empty payload.
//   - Sensitive is extension type 1 whose payload is the encoding of the
//     unmarked value. A value is marked at most once, and the mark sits
//     outside any dynamic wrapper.
//   - At a dynamic position, a value with a concrete type is the pair
//     [type as JSON, value].
//   - A number that is an integer within int64 is a MessagePack integer in
//     its smallest form. Any other number is a string holding its canonical
//     decimal form.
//   - Maps and objects are MessagePack maps with keys in bytewise order.
//     Every object attribute is present, null or not.
//   - Sets are arrays in the order of their elements' encodings, without
//     duplicates.
//
// The encoding is canonical: equal values always encode to the same bytes,
// which is what lets fleetrd hash plans. The decoder also accepts integers
// and floats in any MessagePack form, numbers as decimal strings, and map
// keys in any order, so providers written with other MessagePack libraries
// interoperate.
package value
