package native

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const javacAnswerForTest = `{"files":3,"errors":1,
"calls":[{"from":"a/A.java","fromName":"m","fromLine":4,"to":"b/B.java","toName":"n","toLine":7,"line":5,"col":9,"lambda":true,"lambdaAt":"5:3","ref":true},
 {"from":"a/A.java","fromName":"m","fromLine":4,"line":6,"col":2,"ext":"getInstance","extOwner":"Cipher","extPkg":"javax.crypto","extType":"Cipher","extPlatform":true,"extProject":true,"args":["AES",""],"recv":"3:1"}],
"members":[{"from":"a/A.java","fromName":"é𝒳","fromLine":4,"to":"b/B.java","toName":"f","toLine":2,"write":true}],
"decls":[{"f":"a/A.java","k":"class","n":"A","q":"a.A","p":"","s":1,"e":9,"b":"Base"}],
"exts":[{"from":"a/A.java","fromName":"m","fromLine":4,"line":1,"col":1,"extPkg":"org.x","extType":"T"}],
"inherited":[{"f":"a/A.java","n":"m","l":4,"owner":"o.O","member":"g","ann":["GetMapping(\"/x\")"]}],
"later":{"a":[1,{"b":2}]},
"crashed":["c/C.java"]}`

// Reading entry by entry gives what decoding the whole answer gave.
func TestJavacAnswerReadsLikeTheWhole(t *testing.T) {
	var want, got javacPayload
	if err := json.Unmarshal([]byte(javacAnswerForTest), &want); err != nil {
		t.Fatal(err)
	}
	names := javacNames{}
	if err := got.readFrom(strings.NewReader(javacAnswerForTest+"\n"), names); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	// A second run of the pass adds to the first.
	if err := got.readFrom(strings.NewReader(javacAnswerForTest), names); err != nil {
		t.Fatal(err)
	}
	if got.Files != 6 || got.Errors != 2 || len(got.Calls) != 4 || len(got.Crashed) != 2 || !reflect.DeepEqual(got.Calls[2:], want.Calls) {
		t.Fatalf("two answers: %+v", got)
	}
}

// An answer that breaks off, or says it failed, adds nothing.
func TestJavacAnswerThatIsNotOne(t *testing.T) {
	var p javacPayload
	names := javacNames{}
	if err := p.readFrom(strings.NewReader(javacAnswerForTest), names); err != nil {
		t.Fatal(err)
	}
	before := p
	bad := []string{"", "[]", `{"error":"java.lang.OutOfMemoryError"}`, `{"files":"x"}`, `{"calls":{}}`, javacAnswerForTest + "x", javacAnswerForTest + javacAnswerForTest}
	for i := 1; i < len(javacAnswerForTest); i += 7 {
		bad = append(bad, javacAnswerForTest[:i])
	}
	for _, s := range bad {
		if err := p.readFrom(strings.NewReader(s), names); err == nil {
			t.Fatalf("accepted %q", s)
		}
		if !reflect.DeepEqual(p, before) {
			t.Fatalf("%q changed the payload", s)
		}
	}
}
