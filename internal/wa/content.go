package wa

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

// Polls, events, and the buttons, lists and templates businesses send, turned
// into the text a person reads on the phone. Before, a poll read as "[poll]"
// and a bank's message with buttons as "[interactive message]" or as nothing,
// so a reader saw an answer without the question.
//
// Ids that only a program uses, such as which row of a list was picked, are
// left out. What is kept is what the screen shows.

// Caps on what one message can add, so a malformed message cannot fill a
// page on its own.
const (
	maxChoices        = 50
	maxCards          = 10
	maxButtonJSON     = 10_000
	maxCardsNested    = 2
	maxContactDetails = 8
	maxContactCards   = 20
)

// pollOf finds a poll's question and options in any of WhatsApp's versions of
// it.
func pollOf(msg *waE2E.Message) *waE2E.PollCreationMessage {
	for _, p := range []*waE2E.PollCreationMessage{
		msg.GetPollCreationMessage(),
		msg.GetPollCreationMessageV2(),
		msg.GetPollCreationMessageV3(),
		msg.GetPollCreationMessageV5(),
		msg.GetPollCreationMessageV6(),
	} {
		if p != nil {
			return p
		}
	}
	if inner := msg.GetPollCreationMessageV4().GetMessage(); inner != nil {
		return pollOf(inner)
	}
	return nil
}

// pollOptions lists a poll's option names, or nil for anything else.
func pollOptions(msg *waE2E.Message) []string { return optionNames(pollOf(msg)) }

func optionNames(p *waE2E.PollCreationMessage) []string {
	var names []string
	for _, o := range p.GetOptions() {
		if o.GetOptionName() != "" {
			names = append(names, o.GetOptionName())
		}
	}
	return names
}

func pollText(p *waE2E.PollCreationMessage) string {
	parts := []string{"[poll] " + p.GetName()}
	for _, name := range optionNames(p) {
		parts = append(parts, "- "+name)
	}
	switch n := p.GetSelectableOptionsCount(); {
	case n == 0:
		parts = append(parts, "(any number of answers)")
	case n > 1:
		parts = append(parts, fmt.Sprintf("(up to %d answers)", n))
	}
	return strings.Join(parts, "\n")
}

func pollResultOf(msg *waE2E.Message) *waE2E.PollResultSnapshotMessage {
	if r := msg.GetPollResultSnapshotMessage(); r != nil {
		return r
	}
	return msg.GetPollResultSnapshotMessageV3()
}

func pollResultText(r *waE2E.PollResultSnapshotMessage) string {
	parts := []string{"[poll results] " + r.GetName()}
	for _, v := range r.GetPollVotes() {
		unit := "votes"
		if v.GetOptionVoteCount() == 1 {
			unit = "vote"
		}
		parts = append(parts, fmt.Sprintf("- %s: %d %s", v.GetOptionName(), v.GetOptionVoteCount(), unit))
	}
	return strings.Join(parts, "\n")
}

func eventText(e *waE2E.EventMessage) string {
	title := "[event] " + e.GetName()
	if e.GetIsCanceled() {
		title += " (cancelled)"
	}
	when := func(label string, unix int64) string {
		if unix <= 0 {
			return ""
		}
		return label + time.Unix(unix, 0).UTC().Format("2006-01-02 15:04 UTC")
	}
	where := ""
	if loc := e.GetLocation(); loc != nil {
		where = joinNonEmpty(", ", loc.GetName(), loc.GetAddress())
		if where != "" {
			where = "Where: " + where
		}
	}
	return lines(title, e.GetDescription(), when("Starts: ", e.GetStartTime()),
		when("Ends: ", e.GetEndTime()), where, prefixed("Link: ", e.GetJoinLink()))
}

// interactiveText renders business and bot messages, and the replies to
// them. It returns "" for anything else.
func interactiveText(msg *waE2E.Message) string {
	switch {
	case msg.GetButtonsMessage() != nil:
		b := msg.GetButtonsMessage()
		var labels []string
		for _, btn := range b.GetButtons() {
			labels = append(labels, btn.GetButtonText().GetDisplayText())
		}
		return lines(b.GetText(),
			mediaMarker(b.GetImageMessage() != nil, b.GetVideoMessage() != nil, b.GetDocumentMessage() != nil, b.GetLocationMessage() != nil),
			b.GetContentText(), b.GetFooterText(), choices("[buttons]", labels))

	case msg.GetListMessage() != nil:
		l := msg.GetListMessage()
		var rows []string
		for _, s := range l.GetSections() {
			for _, r := range s.GetRows() {
				rows = append(rows, r.GetTitle())
			}
		}
		return lines(l.GetTitle(), l.GetDescription(), l.GetFooterText(), choices("[options]", rows))

	case msg.GetTemplateMessage() != nil:
		t := msg.GetTemplateMessage()
		h := t.GetHydratedTemplate()
		if h == nil {
			h = t.GetHydratedFourRowTemplate()
		}
		if h == nil {
			return interactiveBody(t.GetInteractiveMessageTemplate(), 0)
		}
		var labels []string
		for _, btn := range h.GetHydratedButtons() {
			switch {
			case btn.GetQuickReplyButton() != nil:
				labels = append(labels, btn.GetQuickReplyButton().GetDisplayText())
			case btn.GetUrlButton() != nil:
				labels = append(labels, withDetail(btn.GetUrlButton().GetDisplayText(), btn.GetUrlButton().GetURL()))
			case btn.GetCallButton() != nil:
				labels = append(labels, withDetail(btn.GetCallButton().GetDisplayText(), btn.GetCallButton().GetPhoneNumber()))
			}
		}
		return lines(h.GetHydratedTitleText(),
			mediaMarker(h.GetImageMessage() != nil, h.GetVideoMessage() != nil, h.GetDocumentMessage() != nil, h.GetLocationMessage() != nil),
			h.GetHydratedContentText(), h.GetHydratedFooterText(), choices("[buttons]", labels))

	case msg.GetInteractiveMessage() != nil:
		return interactiveBody(msg.GetInteractiveMessage(), 0)

	// Replies carry what the person tapped, which is what the phone shows.
	case msg.GetButtonsResponseMessage() != nil:
		return msg.GetButtonsResponseMessage().GetSelectedDisplayText()
	case msg.GetListResponseMessage() != nil:
		r := msg.GetListResponseMessage()
		return firstNonEmpty(r.GetTitle(), r.GetDescription())
	case msg.GetTemplateButtonReplyMessage() != nil:
		return msg.GetTemplateButtonReplyMessage().GetSelectedDisplayText()
	case msg.GetInteractiveResponseMessage() != nil:
		return msg.GetInteractiveResponseMessage().GetBody().GetText()
	}
	return ""
}

// interactiveBody renders an interactive message, including the cards of a
// carousel, which are interactive messages themselves.
func interactiveBody(im *waE2E.InteractiveMessage, depth int) string {
	if im == nil {
		return ""
	}
	h := im.GetHeader()
	var labels []string
	for _, btn := range im.GetNativeFlowMessage().GetButtons() {
		labels = append(labels, nativeFlowLabel(btn))
	}
	parts := []string{
		h.GetTitle(), h.GetSubtitle(),
		mediaMarker(h.GetImageMessage() != nil, h.GetVideoMessage() != nil, h.GetDocumentMessage() != nil, h.GetLocationMessage() != nil),
		im.GetBody().GetText(), im.GetFooter().GetText(), choices("[buttons]", labels),
	}
	if depth < maxCardsNested {
		for i, card := range im.GetCarouselMessage().GetCards() {
			if i == maxCards {
				parts = append(parts, fmt.Sprintf("[%d more cards]", len(im.GetCarouselMessage().GetCards())-maxCards))
				break
			}
			if body := interactiveBody(card, depth+1); body != "" {
				parts = append(parts, fmt.Sprintf("[card %d]\n%s", i+1, body))
			}
		}
	}
	return lines(parts...)
}

// nativeFlowLabel reads a button's label from its JSON parameters, with the
// link, number or code it carries. A code to copy, such as a payment code,
// is often the whole point of the message.
func nativeFlowLabel(btn *waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton) string {
	raw := btn.GetButtonParamsJSON()
	if raw == "" || len(raw) > maxButtonJSON {
		return ""
	}
	var p struct {
		DisplayText string `json:"display_text"`
		URL         string `json:"url"`
		PhoneNumber string `json:"phone_number"`
		CopyCode    string `json:"copy_code"`
	}
	if json.Unmarshal([]byte(raw), &p) != nil {
		return ""
	}
	return withDetail(p.DisplayText, firstNonEmpty(p.CopyCode, p.URL, p.PhoneNumber))
}

func withDetail(label, detail string) string {
	switch {
	case detail == "":
		return label
	case label == "":
		return detail
	}
	return label + " (" + detail + ")"
}

// choices lists button or option labels on one line.
func choices(label string, items []string) string {
	var kept []string
	for _, it := range items {
		if it = strings.TrimSpace(it); it != "" {
			kept = append(kept, it)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	if len(kept) > maxChoices {
		kept = append(kept[:maxChoices], fmt.Sprintf("and %d more", len(kept)-maxChoices))
	}
	return label + " " + strings.Join(kept, " | ")
}

func mediaMarker(image, video, document, location bool) string {
	switch {
	case image:
		return "[image]"
	case video:
		return "[video]"
	case document:
		return "[document]"
	case location:
		return "[location]"
	}
	return ""
}

func prefixed(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}

func lines(parts ...string) string { return joinNonEmpty("\n", parts...) }

func joinNonEmpty(sep string, parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, sep)
}

// viewOnceMedia reports a photo, video or voice note sent to be seen once:
// one that came inside a view-once envelope, or carries the flag itself.
//
// Bots also use the view-once envelope to carry buttons and lists, which
// are not view-once in any sense the person sees, so the envelope alone only
// counts around media.
func viewOnceMedia(msg *waE2E.Message, inEnvelope bool) bool {
	img, vid, aud, ptv := msg.GetImageMessage(), msg.GetVideoMessage(), msg.GetAudioMessage(), msg.GetPtvMessage()
	if img == nil && vid == nil && aud == nil && ptv == nil {
		return false
	}
	return inEnvelope || img.GetViewOnce() || vid.GetViewOnce() || aud.GetViewOnce() || ptv.GetViewOnce()
}

// viewOnceText says what was sent, with its caption if it had one, and never
// anything that would let it be opened again.
func viewOnceText(msg *waE2E.Message) string {
	kind, caption := "view-once message", ""
	switch {
	case msg.GetImageMessage() != nil:
		kind, caption = "view-once photo", msg.GetImageMessage().GetCaption()
	case msg.GetVideoMessage() != nil:
		kind, caption = "view-once video", msg.GetVideoMessage().GetCaption()
	case msg.GetPtvMessage() != nil:
		kind, caption = "view-once video note", msg.GetPtvMessage().GetCaption()
	case msg.GetAudioMessage().GetPTT():
		kind = "view-once voice note"
	case msg.GetAudioMessage() != nil:
		kind = "view-once audio"
	}
	return joinNonEmpty(" ", "["+kind+"]", caption)
}

// mentionsOf lists the people a message @-mentions, by the JID WhatsApp
// gives, each once.
func mentionsOf(ci *waE2E.ContextInfo) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range ci.GetMentionedJID() {
		jid := normalizeJID(s)
		if jid.IsEmpty() {
			continue
		}
		s = jid.String()
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func locationText(m *waE2E.LocationMessage) string {
	if m == nil {
		return ""
	}
	coords := ""
	if lat, lon := m.GetDegreesLatitude(), m.GetDegreesLongitude(); lat != 0 || lon != 0 {
		coords = fmt.Sprintf("Coordinates: %.6f, %.6f", lat, lon)
	}
	return lines("[location]", m.GetName(), m.GetAddress(), m.GetComment(), m.GetURL(), coords)
}

func liveLocationText(m *waE2E.LiveLocationMessage) string {
	if m == nil {
		return ""
	}
	coords := ""
	if lat, lon := m.GetDegreesLatitude(), m.GetDegreesLongitude(); lat != 0 || lon != 0 {
		coords = fmt.Sprintf("Coordinates: %.6f, %.6f", lat, lon)
	}
	return lines("[live location]", m.GetCaption(), coords)
}

func contactText(m *waE2E.ContactMessage) string {
	if m == nil {
		return ""
	}
	parts := []string{"[contact card]", m.GetDisplayName()}
	parts = append(parts, vcardDetails(m.GetVcard())...)
	return lines(parts...)
}

func vcardDetails(vcard string) []string {
	if vcard == "" {
		return nil
	}
	// Unfold RFC 2425/6350 folded lines before scanning properties.
	unfolded := strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "").Replace(vcard)
	unfolded = strings.ReplaceAll(unfolded, "\r\n", "\n")

	var out []string
	seen := map[string]bool{}
	unescape := strings.NewReplacer(`\,`, `,`, `\;`, `;`, `\n`, " ", `\N`, " ")
	for _, line := range strings.Split(unfolded, "\n") {
		prop, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(prop, ";")
		if _, after, hasGroup := strings.Cut(name, "."); hasGroup {
			name = after
		}
		name = strings.ToUpper(strings.TrimSpace(name))
		switch name {
		case "ORG":
			var orgParts []string
			for _, p := range strings.Split(val, ";") {
				if p = strings.TrimSpace(unescape.Replace(p)); p != "" {
					orgParts = append(orgParts, p)
				}
			}
			val = strings.Join(orgParts, ", ")
		case "TEL", "EMAIL":
			val = strings.TrimSpace(unescape.Replace(val))
		default:
			continue
		}
		if val == "" {
			continue
		}
		entry := name + ": " + val
		if seen[entry] {
			continue
		}
		seen[entry] = true
		out = append(out, entry)
		if len(out) >= maxContactDetails {
			break
		}
	}
	return out
}

func contactsArrayText(m *waE2E.ContactsArrayMessage) string {
	if m == nil {
		return ""
	}
	parts := []string{"[contact cards]", m.GetDisplayName()}
	contacts := m.GetContacts()
	for i, c := range contacts {
		if i == maxContactCards {
			parts = append(parts, fmt.Sprintf("... and %d more", len(contacts)-maxContactCards))
			break
		}
		if card := contactText(c); card != "" {
			parts = append(parts, card)
		}
	}
	return lines(parts...)
}

func groupInviteText(m *waE2E.GroupInviteMessage) string {
	if m == nil {
		return ""
	}
	return lines("[group invite]", m.GetGroupName(), m.GetCaption())
}

func formatAmount1000(amount1000 int64, currency string) string {
	if amount1000 <= 0 {
		return ""
	}
	whole := amount1000 / 1000
	frac := (amount1000 % 1000) / 10
	val := fmt.Sprintf("%d.%02d", whole, frac)
	if c := strings.TrimSpace(currency); c != "" {
		return c + " " + val
	}
	return val
}

func productText(m *waE2E.ProductMessage) string {
	if m == nil {
		return ""
	}
	p := m.GetProduct()
	cat := m.GetCatalog()
	title := firstNonEmpty(p.GetTitle(), cat.GetTitle())
	desc := firstNonEmpty(p.GetDescription(), cat.GetDescription())
	price := formatAmount1000(p.GetSalePriceAmount1000(), p.GetCurrencyCode())
	if price == "" {
		price = formatAmount1000(p.GetPriceAmount1000(), p.GetCurrencyCode())
	}
	return lines("[product]", title, price, desc, p.GetURL(), m.GetBody(), m.GetFooter())
}

func orderText(m *waE2E.OrderMessage) string {
	if m == nil {
		return ""
	}
	items := ""
	if n := m.GetItemCount(); n > 0 {
		if n == 1 {
			items = "1 item"
		} else {
			items = fmt.Sprintf("%d items", n)
		}
	}
	total := formatAmount1000(m.GetTotalAmount1000(), m.GetTotalCurrencyCode())
	return lines("[order]", m.GetOrderTitle(), items, total, m.GetMessage())
}
