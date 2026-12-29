package parsers

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/propelgrid/safebridge-mcp/internal/model"
)

var readVerbs = wordSet("get list query")
var httpReadWords = wordSet("get list query find search fetch read show view describe check count lookup retrieve download watch")

// clearVerbs change data wherever they appear in a name: ListMemberDelete, userDelete, GetNamespacedPodExec.
var clearVerbs = wordSet(`accept acknowledge activate approve attach ban bump cancel clear confirm create deactivate decline decrement delete deprovision destroy
	disable disconnect dismiss drop enable enroll erase exec execute flush increment insert invalidate invoke kill logoff logout mark modify mute pause portforward promote provision proxy publish purge
	reactivate reboot redeem regenerate reject remove rename renew reopen replace resend reserve reset restart restore resume revoke rollback rotate
	save send settle signin signout submit subscribe suspend terminate toggle trigger truncate unban unblock undo unenroll unlock unmute unpublish unsubscribe update upsert void wipe withdraw`)

// nounVerbs are often nouns (GetRefundStatus, getIssue), so they only count as the first word, after "and", "or" or
// "then", or as the last word of a name without a read word (orderRefund, but not getRefund).
var nounVerbs = wordSet(`add adjust apply archive assign block capture charge close complete credit debit edit expire generate grant import issue lock log merge move pay post
	process put record refresh refund register release reverse run schedule set sign start stop switch sync transfer upload write`)

// lastVerbs are hardly ever nouns, so they count as the last word even after "get" or "list": ListMemberAdd.
var lastVerbs = wordSet("add apply assign")

var joiners = wordSet("and or then")

var compensatingVerbs = wordSet("cancel delete remove reverse revoke undo void")

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// words splits GetClaimLedger, get_claim_ledger and getHTTPStatus into lower-case words.
func words(name string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = nil
		}
	}
	rs := []rune(name)
	for i, r := range rs {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) && i > 0 &&
			(!unicode.IsUpper(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1]))) {
			flush()
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

// changesData reports whether a name says the operation changes something. No list of verbs is ever complete, so this
// is a guess: inspect shows it, and overrides in safebridge.yaml correct it.
func changesData(name string) bool {
	ws := words(name)
	reads := slices.ContainsFunc(ws, func(w string) bool { return httpReadWords[w] })
	for i, w := range ws {
		last := i == len(ws)-1 && (lastVerbs[w] || !reads)
		if clearVerbs[w] || (nounVerbs[w] && (i == 0 || joiners[ws[i-1]] || last)) {
			return true
		}
	}
	if len(ws) == 1 { // deleteuser: no word boundaries to go by
		for v := range clearVerbs {
			if len(v) >= 6 && strings.Contains(ws[0], v) {
				return true
			}
		}
	}
	return false
}

// LooksLikeID reports whether a field name says which record is meant, as claimId and invoice_number do.
func LooksLikeID(name string) bool {
	ws := words(name)
	if len(ws) == 0 {
		return false
	}
	last := ws[len(ws)-1]
	return idWords[last] || (len(ws) == 1 && strings.HasSuffix(last, "id") && !notIDs[last])
}

// Creates reports whether a name says the operation makes a new record, whose ID may not exist yet.
func Creates(name string) bool {
	ws := words(name)
	if len(ws) == 1 {
		return strings.HasPrefix(ws[0], "create") || strings.HasPrefix(ws[0], "insert") || createVerbs[ws[0]]
	}
	return len(ws) > 0 && createVerbs[ws[0]]
}

var createVerbs = wordSet("add book create generate import insert issue log make new open place post record register request schedule send submit")
var idWords = wordSet("guid id identifier ids key nbr no nr num number ref reference uuid")
var notIDs = wordSet("bid grid invalid paid valid void")

// isReadOperation classifies a SOAP operation, where the name is all there is. Any "and", "or", "then" or "next"
// makes it a write: GetAndTouchRecord and GetNextInvoiceNumber both change something.
func isReadOperation(name string) bool {
	ws := words(name)
	return len(ws) > 0 && readVerbs[ws[0]] && !changesData(name) &&
		!slices.ContainsFunc(ws, func(w string) bool { return joiners[w] || w == "next" })
}

// getChangesData spots old APIs that change data on GET. The path counts too, but nouns in it (/issue/{id}) only
// when the operation's name does not already say it reads.
func getChangesData(operationID, path string) bool {
	if changesData(operationID) {
		return true
	}
	named := slices.ContainsFunc(words(operationID), func(w string) bool { return httpReadWords[w] })
	return slices.ContainsFunc(strings.Split(path, "/"), func(segment string) bool {
		if segment == "" || strings.HasPrefix(segment, "{") {
			return false
		}
		first := words(segment)
		return len(first) > 0 && (clearVerbs[first[0]] || (!named && changesData(segment)))
	})
}

// ApplyOverrides corrects the read/write guess per tool. It returns names that match no tool.
// "read" is only allowed where the guess was open: an HTTP GET, or a SOAP operation named like a read.
func ApplyOverrides(tools []model.ToolDef, overrides map[string]string) (unknown []string, err error) {
	for name, kind := range overrides {
		i := slices.IndexFunc(tools, func(t model.ToolDef) bool { return t.Name == name })
		if i < 0 {
			unknown = append(unknown, name)
			continue
		}
		t := &tools[i]
		switch kind {
		case "write":
			if t.ReadOnly {
				t.ReadOnly, t.Safety = false, model.SafetyCreateDelete
			}
		case "read":
			ws := words(t.Method)
			if t.Method != "GET" && (t.Protocol != model.ProtocolSOAP || len(ws) == 0 || !httpReadWords[ws[0]]) {
				return nil, fmt.Errorf("overrides.%s: %s cannot be served as a read", name, t.Method)
			}
			t.ReadOnly, t.Safety = true, model.SafetyRead
			t.SuggestedSnapshot, t.SuggestedRollback = nil, nil
		default:
			return nil, fmt.Errorf("overrides.%s must be read or write, not %q", name, kind)
		}
	}
	slices.Sort(unknown)
	return unknown, nil
}
