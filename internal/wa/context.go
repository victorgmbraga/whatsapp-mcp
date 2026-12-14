package wa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

type Group struct {
	Subject             string   `json:"subject"`
	Description         string   `json:"description,omitempty"`
	Owner               string   `json:"owner,omitempty"`
	AdminsOnlyPosting   bool     `json:"admins_only_posting"`
	AdminsOnlyEditing   bool     `json:"admins_only_editing"`
	ApprovalRequired    bool     `json:"approval_required"`
	DisappearingSeconds uint32   `json:"disappearing_seconds"`
	Members             []Member `json:"members"`
}

type Member struct {
	JID        string `json:"jid"`
	Name       string `json:"name,omitempty"`
	Admin      bool   `json:"admin"`
	SuperAdmin bool   `json:"super_admin"`
}

func (c *Client) GroupInfo(ctx context.Context, chat string) (*Group, error) {
	jid, err := types.ParseJID(chat)
	if err != nil || jid.Server != types.GroupServer {
		return nil, errors.New("expected a group JID")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	info, err := c.wm.GetGroupInfo(ctx, jid)
	if err != nil {
		return nil, fmt.Errorf("group information unavailable: %w", err)
	}
	return c.groupDetails(ctx, info)
}

func (c *Client) groupDetails(ctx context.Context, info *types.GroupInfo) (*Group, error) {
	g := &Group{
		Subject: info.Name, Description: info.Topic,
		AdminsOnlyPosting: info.IsAnnounce, AdminsOnlyEditing: info.IsLocked,
		ApprovalRequired:    info.IsJoinApprovalRequired,
		DisappearingSeconds: info.DisappearingTimer,
	}
	if !info.OwnerJID.IsEmpty() {
		g.Owner = info.OwnerJID.ToNonAD().String()
	}
	ids := make([]string, 0, len(info.Participants))
	for _, p := range info.Participants {
		ids = append(ids, p.JID.ToNonAD().String())
	}
	names, err := c.st.ContactNames(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i, p := range info.Participants {
		g.Members = append(g.Members, Member{JID: ids[i], Name: firstNonEmpty(names[ids[i]], p.DisplayName), Admin: p.IsAdmin || p.IsSuperAdmin, SuperAdmin: p.IsSuperAdmin})
	}
	return g, nil
}

func (c *Client) ProfilePicture(ctx context.Context, chat string) ([]byte, error) {
	jid, err := types.ParseJID(chat)
	if err != nil || (jid.Server != types.GroupServer && jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer) {
		return nil, errors.New("expected a person or group JID")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	info, err := c.wm.GetProfilePictureInfo(ctx, jid, nil)
	if errors.Is(err, whatsmeow.ErrProfilePictureNotSet) || errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized) {
		return nil, nil
	}
	if err != nil || info == nil {
		return nil, errors.New("could not look up profile picture")
	}
	return fetchPicture(ctx, info.URL, http.DefaultTransport)
}

// Keep the CDN URL inside the service, even on errors. No redirects.
func fetchPicture(ctx context.Context, raw string, transport http.RoundTripper) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.HasSuffix(u.Hostname(), ".whatsapp.net") || u.Port() != "" || u.User != nil {
		return nil, errors.New("unexpected profile picture address")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, errors.New("invalid profile picture address")
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, errors.New("could not fetch profile picture")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("profile picture unavailable")
	}
	const limit = 2 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit || http.DetectContentType(data) != "image/jpeg" {
		return nil, errors.New("invalid or oversized profile picture")
	}
	return data, nil
}
