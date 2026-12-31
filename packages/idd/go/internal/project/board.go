package project

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

type BoardItem struct {
	ID      string
	Content struct {
		Ref
		Type string `json:"__typename"`
	}
	Archived *bool `json:"isArchived"`
	Status   *struct {
		OptionID string
		Field    struct{ ID string }
	}
	Details *struct {
		Text  string
		Field struct{ ID string }
	}
}

type Board struct {
	Items                   map[string]BoardItem
	statusName, detailsName string
}

type projectMeta struct {
	ID                              string
	Public, Closed, ViewerCanUpdate *bool
	Owner                           struct {
		Type  string `json:"__typename"`
		Login string
	}
}

const projectIdentity = `id public closed viewerCanUpdate owner{__typename ... on User{login} ... on Organization{login}}`

func (m projectMeta) verify(c Config) error {
	if m.ID != c.ID || (m.Owner.Type != "User" && m.Owner.Type != "Organization") || !strings.EqualFold(m.Owner.Login, c.Owner) || m.Public == nil || *m.Public || m.Closed == nil || *m.Closed {
		return errors.New("configured Project is not verified as the intended private, open board")
	}
	if c.Writes() && (m.ViewerCanUpdate == nil || !*m.ViewerCanUpdate) {
		return errors.New("Project credential cannot update the intended board")
	}
	return nil
}

func (gh *GitHub) Board(ctx context.Context, c Config) (Board, error) {
	type field struct {
		ID, Name, DataType string
		Options            []struct{ ID string }
	}
	fields, err := collect(nil, func(after any) (connection[field], error) {
		// Keep identity validation on every page, not just on the first response.
		var data struct {
			Node struct {
				projectMeta
				Fields connection[field]
			}
		}
		err := gh.g.call(ctx, "Project fields", `query($id:ID!,$after:String){node(id:$id){... on ProjectV2{`+projectIdentity+` fields(first:50,after:$after){`+paging+` nodes{... on ProjectV2FieldCommon{id name dataType} ... on ProjectV2SingleSelectField{options{id}}}}}}}`, map[string]any{"id": c.ID, "after": after}, &data, false)
		if err == nil {
			err = data.Node.projectMeta.verify(c)
		}
		return data.Node.Fields, err
	})
	if err != nil {
		return Board{}, err
	}
	b := Board{Items: map[string]BoardItem{}}
	options := map[string]bool{}
	for _, f := range fields {
		switch {
		case f.ID == c.StatusField && f.DataType == "SINGLE_SELECT":
			b.statusName = f.Name
			for _, op := range f.Options {
				options[op.ID] = true
			}
		case c.DetailsField != "" && f.ID == c.DetailsField && f.DataType == "TEXT":
			b.detailsName = f.Name
		}
	}
	if b.statusName == "" || c.DetailsField != "" && b.detailsName == "" {
		return Board{}, errors.New("configured Project field ID or field type not found")
	}
	for s, id := range c.Options {
		if !options[id] {
			return Board{}, fmt.Errorf("option ID for %s does not belong to configured status field", s)
		}
	}
	for _, f := range fields {
		if f.Name == b.statusName && f.ID != c.StatusField || b.detailsName != "" && f.Name == b.detailsName && f.ID != c.DetailsField {
			return Board{}, errors.New("configured Project field name is ambiguous")
		}
	}
	details := b.detailsName
	if details == "" {
		details = b.statusName
	} // the conditional selection is skipped
	items, err := collect(nil, func(after any) (connection[BoardItem], error) {
		var data struct {
			Node struct{ Items connection[BoardItem] }
		}
		err := gh.g.call(ctx, "Project items", `query($id:ID!,$after:String,$status:String!,$details:String!,$withDetails:Boolean!){node(id:$id){... on ProjectV2{items(first:50,after:$after,archivedStates:[ARCHIVED,NOT_ARCHIVED]){`+paging+` nodes{
   id isArchived content{__typename ... on Issue{`+refFields+`} ... on PullRequest{`+refFields+`}}
   status:fieldValueByName(name:$status){... on ProjectV2ItemFieldSingleSelectValue{optionId field{... on ProjectV2FieldCommon{id}}}}
   details:fieldValueByName(name:$details) @include(if:$withDetails){... on ProjectV2ItemFieldTextValue{text field{... on ProjectV2FieldCommon{id}}}}
  }}}}}`, map[string]any{"id": c.ID, "after": after, "status": b.statusName, "details": details, "withDetails": b.detailsName != ""}, &data, false)
		return data.Node.Items, err
	})
	if err != nil {
		return Board{}, err
	}
	for _, i := range items {
		if i.Content.Type == "DraftIssue" {
			continue
		}
		if (i.Content.Type != "Issue" && i.Content.Type != "PullRequest") || !validRef(i.Content.Ref) || !idPattern.MatchString(i.ID) || i.Archived == nil {
			return Board{}, errors.New("Project contains unreadable items; cannot safely determine existing membership")
		}
		if i.Status != nil && (i.Status.Field.ID != c.StatusField || !idPattern.MatchString(i.Status.OptionID)) || i.Details != nil && i.Details.Field.ID != c.DetailsField {
			return Board{}, errors.New("Project item field identity does not match configuration")
		}
		if _, exists := b.Items[i.Content.ID]; exists {
			return Board{}, errors.New("ambiguous duplicate Project membership")
		}
		b.Items[i.Content.ID] = i
	}
	return b, nil
}

func (gh *GitHub) Guard(ctx context.Context, c Config) error {
	if !c.Writes() || !c.NoExternalAutomation {
		return errors.New("Project writes not authorized")
	}
	type workflow struct {
		ID      string
		Enabled *bool
	}
	ws, err := collect(nil, func(after any) (connection[workflow], error) {
		var data struct {
			Node struct {
				projectMeta
				Workflows connection[workflow]
			}
		}
		err := gh.g.call(ctx, "Project workflows", `query($id:ID!,$after:String){node(id:$id){... on ProjectV2{`+projectIdentity+` workflows(first:50,after:$after){`+paging+` nodes{id enabled}}}}}`, map[string]any{"id": c.ID, "after": after}, &data, false)
		if err == nil {
			err = data.Node.projectMeta.verify(c)
		}
		return data.Node.Workflows, err
	})
	if err != nil {
		return err
	}
	for _, w := range ws {
		if !idPattern.MatchString(w.ID) || w.Enabled == nil || *w.Enabled {
			return errors.New("disable all built-in Project workflows before writes; workflow safety unverified")
		}
	}
	return nil
}

func (gh *GitHub) Add(ctx context.Context, project, content string) (string, error) {
	var data struct {
		AddProjectV2ItemByID struct {
			Item struct {
				ID      string
				Content struct{ ID string }
			}
		}
	}
	err := gh.g.call(ctx, "add Project item", `mutation($project:ID!,$content:ID!){addProjectV2ItemById(input:{projectId:$project,contentId:$content}){item{id content{... on Issue{id} ... on PullRequest{id}}}}}`, map[string]any{"project": project, "content": content}, &data, true)
	item := data.AddProjectV2ItemByID.Item
	if err == nil && (!idPattern.MatchString(item.ID) || item.Content.ID != content) {
		err = errors.New("Project add unconfirmed; re-read on next reconciliation")
	}
	return item.ID, err
}

func (gh *GitHub) Update(ctx context.Context, project, item, field string, value map[string]string) error {
	var data struct {
		UpdateProjectV2ItemFieldValue struct{ ProjectV2Item struct{ ID string } }
	}
	err := gh.g.call(ctx, "update Project field", `mutation($project:ID!,$item:ID!,$field:ID!,$value:ProjectV2FieldValue!){updateProjectV2ItemFieldValue(input:{projectId:$project,itemId:$item,fieldId:$field,value:$value}){projectV2Item{id}}}`, map[string]any{"project": project, "item": item, "field": field, "value": value}, &data, true)
	if err == nil && data.UpdateProjectV2ItemFieldValue.ProjectV2Item.ID != item {
		err = errors.New("Project update unconfirmed; re-read on next reconciliation")
	}
	return err
}
