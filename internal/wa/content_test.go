package wa

import (
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// Business and bot messages read as what the screen shows: the question, the
// choices, and the code or link a button carries. Ids stay out.
func TestBusinessMessagesReadAsText(t *testing.T) {
	native := func(name, params string) *waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton {
		return &waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{Name: proto.String(name), ButtonParamsJSON: proto.String(params)}
	}
	card := func(body string) *waE2E.InteractiveMessage {
		return &waE2E.InteractiveMessage{Body: &waE2E.InteractiveMessage_Body{Text: proto.String(body)}}
	}

	cases := []struct {
		name string
		msg  *waE2E.Message
		want string
	}{
		{"buttons", &waE2E.Message{ButtonsMessage: &waE2E.ButtonsMessage{
			Header:      &waE2E.ButtonsMessage_ImageMessage{ImageMessage: &waE2E.ImageMessage{}},
			ContentText: proto.String("Confirm your appointment on Monday?"),
			FooterText:  proto.String("Clinic"),
			Buttons: []*waE2E.ButtonsMessage_Button{
				{ButtonID: proto.String("id-yes"), ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("Yes")}},
				{ButtonID: proto.String("id-no"), ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("No")}},
			},
		}}, "[image]\nConfirm your appointment on Monday?\nClinic\n[buttons] Yes | No"},

		{"list", &waE2E.Message{ListMessage: &waE2E.ListMessage{
			Title: proto.String("Menu"), Description: proto.String("Pick a size"), ButtonText: proto.String("See options"),
			Sections: []*waE2E.ListMessage_Section{{Rows: []*waE2E.ListMessage_Row{
				{Title: proto.String("Small"), RowID: proto.String("row-1")}, {Title: proto.String("Large"), RowID: proto.String("row-2")},
			}}},
		}}, "Menu\nPick a size\n[options] Small | Large"},

		{"template", &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
			Format: &waE2E.TemplateMessage_HydratedFourRowTemplate_{HydratedFourRowTemplate: &waE2E.TemplateMessage_HydratedFourRowTemplate{
				HydratedContentText: proto.String("Your parcel is on its way"),
				HydratedButtons: []*waE2E.HydratedTemplateButton{
					{HydratedButton: &waE2E.HydratedTemplateButton_UrlButton{UrlButton: &waE2E.HydratedTemplateButton_HydratedURLButton{
						DisplayText: proto.String("Track"), URL: proto.String("https://example.com/t/1"),
					}}},
					{HydratedButton: &waE2E.HydratedTemplateButton_CallButton{CallButton: &waE2E.HydratedTemplateButton_HydratedCallButton{
						DisplayText: proto.String("Call us"), PhoneNumber: proto.String("+46 8 000 00"),
					}}},
				},
			}},
		}}, "Your parcel is on its way\n[buttons] Track (https://example.com/t/1) | Call us (+46 8 000 00)"},

		{"interactive with a code to copy", &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
			Header: &waE2E.InteractiveMessage_Header{Title: proto.String("Payment")},
			Body:   &waE2E.InteractiveMessage_Body{Text: proto.String("Pay by Friday")},
			InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
				Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
					native("cta_copy", `{"display_text":"Copy code","copy_code":"PIX-123","id":"x"}`),
					native("quick_reply", `{"display_text":"Paid","id":"paid-1"}`),
					native("broken", `{not json`),
				},
			}},
		}}, "Payment\nPay by Friday\n[buttons] Copy code (PIX-123) | Paid"},

		{"carousel", &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
			Body: &waE2E.InteractiveMessage_Body{Text: proto.String("Offers")},
			InteractiveMessage: &waE2E.InteractiveMessage_CarouselMessage_{CarouselMessage: &waE2E.InteractiveMessage_CarouselMessage{
				Cards: []*waE2E.InteractiveMessage{card("Shoes"), card("Hats")},
			}},
		}}, "Offers\n[card 1]\nShoes\n[card 2]\nHats"},

		{"button reply", &waE2E.Message{ButtonsResponseMessage: &waE2E.ButtonsResponseMessage{
			SelectedButtonID: proto.String("id-yes"), Response: &waE2E.ButtonsResponseMessage_SelectedDisplayText{SelectedDisplayText: "Yes"},
		}}, "Yes"},
		{"list reply", &waE2E.Message{ListResponseMessage: &waE2E.ListResponseMessage{
			Title: proto.String("Large"), SingleSelectReply: &waE2E.ListResponseMessage_SingleSelectReply{SelectedRowID: proto.String("row-2")},
		}}, "Large"},
		{"template reply", &waE2E.Message{TemplateButtonReplyMessage: &waE2E.TemplateButtonReplyMessage{
			SelectedID: proto.String("t-1"), SelectedDisplayText: proto.String("Track"),
		}}, "Track"},
		{"interactive reply", &waE2E.Message{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{
			Body: &waE2E.InteractiveResponseMessage_Body{Text: proto.String("Paid")},
		}}, "Paid"},

		{"empty buttons", &waE2E.Message{ButtonsMessage: &waE2E.ButtonsMessage{}}, "[buttons message]"},
	}
	for _, tc := range cases {
		if got := ExtractText(tc.msg); got != tc.want {
			t.Errorf("%s:\nwant %q\ngot  %q", tc.name, tc.want, got)
		}
	}
}

func TestTooManyChoicesAreCut(t *testing.T) {
	var rows []*waE2E.ListMessage_Row
	for range maxChoices + 5 {
		rows = append(rows, &waE2E.ListMessage_Row{Title: proto.String("x")})
	}
	got := ExtractText(&waE2E.Message{ListMessage: &waE2E.ListMessage{Sections: []*waE2E.ListMessage_Section{{Rows: rows}}}})
	if strings.Count(got, "x") != maxChoices || !strings.HasSuffix(got, "and 5 more") {
		t.Errorf("want %d choices and a count of the rest, got %q", maxChoices, got)
	}
}

func TestPollsAndEventsReadAsText(t *testing.T) {
	start := time.Date(2026, 12, 18, 19, 0, 0, 0, time.UTC)
	cases := []struct {
		name, kind, want string
		msg              *waE2E.Message
	}{
		{"several answers", "poll", "[poll] Which days?\n- Mon\n- Tue\n(any number of answers)",
			&waE2E.Message{PollCreationMessage: &waE2E.PollCreationMessage{
				Name:    proto.String("Which days?"),
				Options: []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("Mon")}, {OptionName: proto.String("Tue")}},
			}}},
		{"results", "poll_results", "[poll results] Lunch on Friday?\n- Pizza: 3 votes\n- Sushi: 1 vote",
			&waE2E.Message{PollResultSnapshotMessage: &waE2E.PollResultSnapshotMessage{
				Name: proto.String("Lunch on Friday?"),
				PollVotes: []*waE2E.PollResultSnapshotMessage_PollVote{
					{OptionName: proto.String("Pizza"), OptionVoteCount: proto.Int64(3)},
					{OptionName: proto.String("Sushi"), OptionVoteCount: proto.Int64(1)},
				},
			}}},
		{"event", "event", "[event] Year-end dinner (cancelled)\nBring a dish\nStarts: 2026-12-18 19:00 UTC\nWhere: Casa, Rua A 1",
			&waE2E.Message{EventMessage: &waE2E.EventMessage{
				Name: proto.String("Year-end dinner"), Description: proto.String("Bring a dish"), IsCanceled: proto.Bool(true),
				StartTime: proto.Int64(start.Unix()),
				Location:  &waE2E.LocationMessage{Name: proto.String("Casa"), Address: proto.String("Rua A 1")},
			}}},
	}
	for _, tc := range cases {
		if got := ExtractText(tc.msg); got != tc.want {
			t.Errorf("%s:\nwant %q\ngot  %q", tc.name, tc.want, got)
		}
		if got := messageType(tc.msg); got != tc.kind {
			t.Errorf("%s: want type %q, got %q", tc.name, tc.kind, got)
		}
	}
}
