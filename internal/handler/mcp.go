package handler

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/sprungknoedl/dagobert/internal/auth"
	"github.com/sprungknoedl/dagobert/internal/model"
)

// mcpProbeID is a case ID no case has, so only a rule that covers every case
// allows it. It lets administrators see all tools before any case exists.
const mcpProbeID = "-"

type mcpObject = map[string]any

// mcpType describes one record type and drives its list and save tools.
type mcpType struct {
	name     string   // plural, used in tool names and as the route segment
	fields   mcpProps // writable fields of the save tool
	required string   // fields a new record needs, for the tool description
	search   []string // text fields the list tool searches, besides custom attributes
	filters  []string // list filters the type supports
	label    string   // name in tool descriptions, if the plural isn't enough
	note     string   // appended to the save tool description
}

// mcpProps maps a field or argument name to its JSON schema.
type mcpProps map[string]any

func mcpString(desc string) any  { return mcpObject{"type": "string", "description": desc} }
func mcpBool(desc string) any    { return mcpObject{"type": "boolean", "description": desc} }
func mcpInteger(desc string) any { return mcpObject{"type": "integer", "description": desc} }
func mcpStrings(desc string) any {
	return mcpObject{"type": "array", "items": mcpObject{"type": "string"}, "description": desc}
}

var mcpCustom = any(mcpObject{
	"type":                 "object",
	"additionalProperties": mcpObject{"type": "string"},
	"description":          `Custom attributes by label, see get_value_lists. "" removes one, the ones not mentioned stay.`,
})

var mcpCaseFields = mcpProps{
	"Name":           mcpString("Required for a new case."),
	"Summary":        mcpString("Executive summary, markdown."),
	"Classification": mcpString("Incident classification."),
	"Severity":       mcpString("A CaseSeverities value, see get_value_lists. Required for a new case."),
	"Outcome":        mcpString("A CaseOutcomes value, see get_value_lists."),
	"OpenedAt":       mcpString("Date as YYYY-MM-DD."),
	"SketchID":       mcpInteger("ID of the linked Timesketch sketch."),
	"Assignees":      mcpStrings("User IDs of the assignees."),
	"Custom":         mcpCustom,
}

var mcpTypes = []mcpType{
	{
		name: "events",
		fields: mcpProps{
			"Time":       mcpString("RFC3339 timestamp."),
			"Type":       mcpString("An EventTypes value."),
			"Event":      mcpString("What happened."),
			"Raw":        mcpString("Raw log data."),
			"Source":     mcpString("Where the event was found."),
			"Flagged":    mcpBool("Marks a key event."),
			"Techniques": mcpStrings("MITRE ATT&CK technique IDs."),
			"Assets":     mcpStrings("Names of the involved assets, missing ones are created."),
			"Indicators": mcpStrings("Values of the involved indicators, missing ones are created."),
			"Custom":     mcpCustom,
		},
		required: "Time, Type, Event",
		search:   []string{"Event", "Raw", "Source", "Type", "Techniques"},
		filters:  []string{"type", "flagged", "from", "to"},
	},
	{
		name: "assets",
		fields: mcpProps{
			"Status": mcpString("An AssetStatus value."),
			"Type":   mcpString("An AssetTypes value."),
			"Name":   mcpString("Name, unique within the case."),
			"Addr":   mcpString("Network address."),
			"Notes":  mcpString("Notes."),
			"Custom": mcpCustom,
		},
		required: "Status, Type, Name",
		search:   []string{"Name", "Addr", "Notes", "Type", "Status"},
		filters:  []string{"type", "status"},
	},
	{
		name: "indicators",
		fields: mcpProps{
			"Status":  mcpString("An IndicatorStatus value."),
			"Type":    mcpString("An IndicatorTypes value."),
			"Value":   mcpString("The indicator itself."),
			"TLP":     mcpString("An IndicatorTLPs value."),
			"Source":  mcpString("Where the indicator was found."),
			"Notes":   mcpString("Notes."),
			"Flagged": mcpBool("Marks a key indicator."),
			"Custom":  mcpCustom,
		},
		required: "Status, Type, Value, TLP",
		search:   []string{"Value", "Source", "Notes", "Type", "Status", "TLP"},
		filters:  []string{"type", "status", "flagged"},
	},
	{
		name: "malware",
		fields: mcpProps{
			"Status":   mcpString("A MalwareStatus value."),
			"Path":     mcpString("File path of the sample."),
			"Hash":     mcpString("File hash, letters and digits only."),
			"Notes":    mcpString("Notes."),
			"Password": mcpString("Archive password of the sample."),
			"Asset": mcpObject{
				"type":                 "object",
				"properties":           mcpObject{"ID": mcpString(`ID of the asset, "" removes the link.`)},
				"additionalProperties": false,
				"description":          "Asset the sample was found on.",
			},
			"Custom": mcpCustom,
		},
		required: "Status, Path, Hash",
		search:   []string{"Path", "Hash", "Notes", "Status"},
		filters:  []string{"status"},
	},
	{
		name: "tasks",
		fields: mcpProps{
			"Type":    mcpString("A TaskTypes value."),
			"Task":    mcpString("What needs to be done."),
			"Done":    mcpBool("Whether the task is done."),
			"Timer":   mcpBool("Shows a countdown to the due date."),
			"DateDue": mcpString("RFC3339 timestamp."),
			"OwnerID": mcpString("User ID of the owner."),
			"Custom":  mcpCustom,
		},
		required: "Type, Task",
		search:   []string{"Task", "Type"},
		filters:  []string{"type", "done"},
	},
	{
		name: "investigation",
		fields: mcpProps{
			"Title":       mcpString("The question, hypothesis or lead."),
			"Kind":        mcpString("An InvestigationKinds value."),
			"ParentID":    mcpString(`ID of the parent entry, "" makes the entry top-level. Nesting is one level deep.`),
			"Priority":    mcpString("An InvestigationPriorities value."),
			"OwnerID":     mcpString("User ID of the owner."),
			"Answer":      mcpString("Current best answer, markdown."),
			"Confidence":  mcpString("An InvestigationConfidences value."),
			"Outcome":     mcpString(`An InvestigationOutcomes value, closes the entry and needs an Answer. "" reopens it.`),
			"Supports":    mcpStrings(`Records supporting the entry as "<type>/<ID>", type being events, assets, indicators, malware or evidences. Replaces the list.`),
			"Contradicts": mcpStrings("Records contradicting the entry, like Supports."),
			"Context":     mcpStrings("Records giving context, like Supports."),
			"Custom":      mcpCustom,
		},
		required: "Title, Kind",
		search:   []string{"Title", "Answer", "Kind", "Outcome"},
		label:    "investigation entries (questions, hypotheses and leads)",
		note:     " Outcomes are normally a human decision.",
	},
	{
		name: "notes",
		fields: mcpProps{
			"Title":       mcpString("Title."),
			"Category":    mcpString("Category."),
			"Description": mcpString("Body, markdown."),
			"Custom":      mcpCustom,
		},
		required: "Title, Category",
		search:   []string{"Title", "Category", "Description"},
	},
	{
		name: "evidences",
		fields: mcpProps{
			"Type":     mcpString("An EvidenceTypes value."),
			"Name":     mcpString("File name, unique within the case."),
			"Source":   mcpString("Where the evidence comes from."),
			"Notes":    mcpString("Notes."),
			"Password": mcpString("Archive password of the evidence file."),
			"StartsAt": mcpString("RFC3339 timestamp, start of the covered time range."),
			"EndsAt":   mcpString("RFC3339 timestamp, end of the covered time range."),
			"Custom":   mcpCustom,
		},
		required: "Type, Name",
		search:   []string{"Name", "Type", "Hash", "Source", "Notes"},
		filters:  []string{"type"},
	},
	{
		name: "comments",
		fields: mcpProps{
			"Kind":     mcpObject{"type": "string", "enum": model.CommentKinds, "description": "Type of the commented record."},
			"ObjectID": mcpString("ID of the commented record."),
			"Message":  mcpString("The comment."),
		},
		required: "Kind, ObjectID, Message",
		search:   []string{"Message", "Author", "AuthorName"},
	},
}

var mcpFilterSchemas = mcpProps{
	"type":    mcpString("Only records of this type."),
	"status":  mcpString("Only records with this status."),
	"flagged": mcpBool("Only flagged or only unflagged records."),
	"done":    mcpBool("Only done or only open records."),
	"from":    mcpString("Only events at or after this RFC3339 timestamp."),
	"to":      mcpString("Only events at or before this RFC3339 timestamp."),
}

// mcpTool is a tool together with the route that decides whether it is offered.
type mcpTool struct {
	name     string
	desc     string
	write    bool
	props    mcpProps
	required []string
	method   string // empty for tools every key is offered
	path     string // "{cid}" marks a case tool
	run      func(ctx context.Context, args mcpObject) (any, error)
}

type mcpServer struct {
	h      *Handler
	routes http.Handler
	tools  map[string]mcpTool
}

// NewMcpHandler builds the MCP endpoint. Tools call the JSON routes served by
// routes in-process, as the user of the key, so permission checks, validation,
// automation rules and the evidence log work as they do in the web app. routes
// must include the permission check.
func NewMcpHandler(h *Handler, routes http.Handler) http.Handler {
	m := &mcpServer{h: h, routes: routes, tools: map[string]mcpTool{}}
	srv := server.NewMCPServer("dagobert", "1.0.0", server.WithToolFilter(m.filterTools))
	for _, tool := range m.buildTools() {
		m.add(srv, tool)
	}

	// /mcp requires a key, and the loopback Host check would reject requests
	// forwarded by a reverse proxy on the same host.
	transport := server.NewStreamableHTTPServer(srv, server.WithDisableLocalhostProtection(true))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !auth.IsMCPKey(r) {
			Forbidden(w, r)
			return
		}

		// pick up role changes made by another process
		user := GetUser(r)
		if err := h.ACL.SyncRole(user.ID, user.Role); err != nil {
			Err(w, r, err)
			return
		}
		transport.ServeHTTP(w, r)
	})
}

func (m *mcpServer) add(srv *server.MCPServer, t mcpTool) {
	m.tools[t.name] = t

	schema := mcpObject{"type": "object", "properties": t.props, "additionalProperties": false}
	if len(t.required) > 0 {
		schema["required"] = t.required
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		panic(err) // the schemas are static
	}

	tool := mcp.NewToolWithRawSchema(t.name, t.desc, raw)
	tool.Annotations = mcp.ToolAnnotation{
		ReadOnlyHint:    new(!t.write),
		DestructiveHint: new(t.write),
		OpenWorldHint:   new(false),
	}

	srv.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		v, err := m.call(ctx, t, req.GetArguments())
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		out, err := json.Marshal(v)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(string(out)), nil
	})
}

// call checks the arguments and, for case tools, the access to the case before
// running the tool. The routes check permissions again on every request.
func (m *mcpServer) call(ctx context.Context, t mcpTool, args mcpObject) (any, error) {
	if args == nil {
		args = mcpObject{}
	}
	if err := rejectUnknown(args, t.props); err != nil {
		return nil, err
	}

	if strings.Contains(t.path, "{cid}") {
		cid, _ := args["case_id"].(string)
		if !isPathSegment(cid) || cid == "new" {
			return nil, errors.New("case_id is missing or invalid")
		}
		uid := mcpUser(ctx).ID
		if !m.h.ACL.Allowed(uid, mcpPath(t.path, cid), t.method) {
			return nil, fmt.Errorf("access to case %q denied", cid)
		}
	}

	return t.run(ctx, args)
}

// filterTools drops the tools the user's permissions do not cover. Case tools
// are offered if they are allowed in at least one case.
func (m *mcpServer) filterTools(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	uid := mcpUser(ctx).ID
	allowed, err := m.h.ACL.UserEnforcer(uid)
	if err != nil {
		return nil
	}
	cases, err := m.h.Store.ListCases()
	if err != nil {
		return nil
	}

	cids := []string{mcpProbeID}
	for _, c := range cases {
		cids = append(cids, c.ID)
	}

	return slices.DeleteFunc(slices.Clone(tools), func(tool mcp.Tool) bool {
		t := m.tools[tool.Name]
		if t.method == "" {
			return false
		}
		return !slices.ContainsFunc(cids, func(cid string) bool {
			ok, err := allowed(t.method, mcpPath(t.path, cid))
			return err == nil && ok
		})
	})
}

func (m *mcpServer) buildTools() []mcpTool {
	caseID := mcpString("The ID of the case.")

	tools := []mcpTool{
		{
			name:   "list_cases",
			desc:   "List the cases you can access.",
			props:  listProps(nil),
			method: http.MethodGet, path: "/cases/",
			run: m.listCases,
		},
		{
			name:     "get_case",
			desc:     "Get one case with its assignees and the number of records of each type.",
			props:    mcpProps{"case_id": caseID},
			required: []string{"case_id"},
			method:   http.MethodGet, path: "/cases/{cid}/edit",
			run: m.getCase,
		},
		{
			name:  "get_value_lists",
			desc:  "Get the allowed values of the case data fields and the custom attribute definitions.",
			props: mcpProps{},
			run:   m.getValueLists,
		},
		{
			name:     "update_case",
			desc:     `Update fields of a case. Fields not given stay unchanged, "" clears a text or date field and [] a list.`,
			write:    true,
			props:    withProps(mcpCaseFields, mcpProps{"case_id": caseID}),
			required: []string{"case_id"},
			method:   http.MethodPost, path: "/cases/{cid}/edit",
			run: m.updateCase,
		},
		{
			name:     "create_case",
			desc:     "Create a new case and return it with its ID. Every call creates another case.",
			write:    true,
			props:    withProps(mcpCaseFields, nil),
			required: []string{"Name", "Severity"},
			method:   http.MethodPost, path: "/cases/new",
			run: m.createCase,
		},
	}

	for _, typ := range mcpTypes {
		// comments hang off a record rather than the case
		route := "/cases/{cid}/" + typ.name + "/"
		listPath, savePath := route, route+"new"
		extra := mcpProps{"case_id": caseID}
		required := []string{"case_id"}
		if typ.name == "comments" {
			listPath = "/cases/{cid}/comments/events/" + mcpProbeID + "/"
			savePath = listPath + "new"
			extra["kind"] = mcpObject{"type": "string", "enum": model.CommentKinds, "description": "Type of the commented record."}
			extra["object_id"] = mcpString("ID of the commented record.")
			required = append(required, "kind", "object_id")
		}
		for _, f := range typ.filters {
			extra[f] = mcpFilterSchemas[f]
		}

		list := mcpTool{
			name:     "list_" + typ.name,
			desc:     fmt.Sprintf("List the %s of a case.", cmp.Or(typ.label, typ.name)),
			props:    listProps(extra),
			required: required,
			method:   http.MethodGet, path: listPath,
			run: m.listRecords(typ),
		}

		item := withProps(typ.fields, mcpProps{"ID": mcpString("ID of the record to update, omit to create one.")})
		save := mcpTool{
			name: "save_" + typ.name,
			desc: fmt.Sprintf(`Create or update %s of a case. A record without ID is created and needs %s. `+
				`A record with ID is updated: fields not given stay unchanged, "" clears a text or date field and [] a list. `+
				`Records are saved independently, the response has one result per record.`, cmp.Or(typ.label, typ.name), typ.required) + typ.note,
			write: true,
			props: mcpProps{
				"case_id": caseID,
				"records": mcpObject{
					"type":     "array",
					"minItems": 1,
					"maxItems": 100,
					"items":    mcpObject{"type": "object", "properties": item, "additionalProperties": false},
				},
			},
			required: []string{"case_id", "records"},
			method:   http.MethodPost, path: savePath,
			run: m.saveRecords(typ, item),
		}

		tools = append(tools, list, save)
	}

	return tools
}

func withProps(base, extra mcpProps) mcpProps {
	props := mcpProps{}
	maps.Copy(props, base)
	maps.Copy(props, extra)
	return props
}

func listProps(extra mcpProps) mcpProps {
	return withProps(extra, mcpProps{
		"search": mcpString("Case-insensitive text search."),
		"limit":  mcpInteger("Maximum number of records, 50 by default."),
		"offset": mcpInteger("Number of records to skip."),
	})
}

func rejectUnknown(args mcpObject, props mcpProps) error {
	unknown := []string{}
	for name := range args {
		if _, ok := props[name]; !ok {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return fmt.Errorf("unknown or read-only fields: %s", strings.Join(unknown, ", "))
	}
	return nil
}

// isPathSegment reports whether s can be used as a single URL path element.
func isPathSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`)
}

func mcpPath(path, cid string) string {
	return strings.ReplaceAll(path, "{cid}", cid)
}

func mcpUser(ctx context.Context) model.User {
	user, err := auth.CurrentUser((&http.Request{}).WithContext(ctx))
	if err != nil {
		return model.User{}
	}
	return *user
}

// --------------------------------------
// In-process requests
// --------------------------------------

type mcpResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *mcpResponse) Header() http.Header         { return w.header }
func (w *mcpResponse) WriteHeader(status int)      { w.status = status }
func (w *mcpResponse) Write(b []byte) (int, error) { return w.body.Write(b) }

// request sends one JSON request through the routes as the user in ctx.
func (m *mcpServer) request(ctx context.Context, method, path string, body any) (*mcpResponse, error) {
	buf := &bytes.Buffer{}
	if body != nil {
		if err := json.NewEncoder(buf).Encode(body); err != nil {
			return nil, err
		}
	}

	user := mcpUser(ctx)
	r, err := http.NewRequestWithContext(auth.WithUser(ctx, &user), method, "/", buf)
	if err != nil {
		return nil, err
	}
	r.URL = &url.URL{Path: path}
	r.Header.Set("Accept", "application/json")
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}

	w := &mcpResponse{header: http.Header{}, status: http.StatusOK}
	m.routes.ServeHTTP(w, r)
	return w, nil
}

func (w *mcpResponse) ok() bool {
	return w.status == http.StatusOK || w.status == http.StatusCreated
}

// decode unmarshals the body, keeping numbers as they are.
func (w *mcpResponse) decode(dst any) error {
	dec := json.NewDecoder(bytes.NewReader(w.body.Bytes()))
	dec.UseNumber()
	return dec.Decode(dst)
}

// mcpError is a failed route request: a message and, for validation failures,
// one message per field.
type mcpError struct {
	Error  string            `json:"error"`
	Fields map[string]string `json:"fields,omitempty"`
}

func (w *mcpResponse) failure() mcpError {
	if w.status == http.StatusUnprocessableEntity {
		vr := map[string]struct {
			Message string
			Missing bool
		}{}
		if err := w.decode(&vr); err == nil {
			fields := map[string]string{}
			for name, c := range vr {
				fields[name] = c.Message
				if c.Missing || c.Message == "" {
					fields[name] = "Missing or invalid value."
				}
			}
			return mcpError{Error: "validation failed", Fields: fields}
		}
	}

	body := mcpError{}
	if err := w.decode(&body); err == nil && body.Error != "" {
		return body
	}
	return mcpError{Error: cmp.Or(strings.TrimSpace(w.body.String()), http.StatusText(w.status))}
}

func (e mcpError) err() error {
	msg := []string{e.Error}
	for _, name := range slices.Sorted(maps.Keys(e.Fields)) {
		msg = append(msg, name+": "+e.Fields[name])
	}
	return errors.New(strings.Join(msg, "; "))
}

func (m *mcpServer) get(ctx context.Context, path string, dst any) error {
	w, err := m.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if !w.ok() {
		return w.failure().err()
	}
	return w.decode(dst)
}

// --------------------------------------
// Read tools
// --------------------------------------

// dropCaseRecords removes the record arrays of a case, which are not loaded and
// would bypass paging.
func dropCaseRecords(kase mcpObject) mcpObject {
	for _, key := range []string{"Events", "Assets", "Evidences", "Indicators", "Malware", "Notes", "Tasks"} {
		delete(kase, key)
	}
	return kase
}

func (m *mcpServer) listCases(ctx context.Context, args mcpObject) (any, error) {
	list := []mcpObject{}
	if err := m.get(ctx, "/cases/", &list); err != nil {
		return nil, err
	}
	for _, kase := range list {
		dropCaseRecords(kase)
	}
	return page(list, args, []string{"Name", "Summary", "Classification", "Severity", "Outcome"})
}

func (m *mcpServer) getCase(ctx context.Context, args mcpObject) (any, error) {
	base := "/cases/" + args["case_id"].(string) + "/"
	kase := mcpObject{}
	if err := m.get(ctx, base+"edit", &kase); err != nil {
		return nil, err
	}

	counts := map[string]int{}
	for _, typ := range mcpTypes {
		if typ.name == "comments" {
			continue
		}
		list := []json.RawMessage{}
		if err := m.get(ctx, base+typ.name+"/", &list); err != nil {
			return nil, err
		}
		counts[typ.name] = len(list)
	}

	dropCaseRecords(kase)["Counts"] = counts
	return kase, nil
}

// getValueLists reads the store directly, as the settings routes are only
// available to administrators.
func (m *mcpServer) getValueLists(context.Context, mcpObject) (any, error) {
	vl, err := m.h.Store.ListValueLists()
	if err != nil {
		return nil, err
	}
	custom, err := m.h.Store.ListCustomAttributes()
	if err != nil {
		return nil, err
	}

	lists := map[string][]string{}
	for name, items := range map[string][]model.ValueListItem{
		"AssetStatus":     vl.AssetStatus,
		"AssetTypes":      vl.AssetTypes,
		"CaseSeverities":  vl.CaseSeverities,
		"CaseOutcomes":    vl.CaseOutcomes,
		"EventTypes":      vl.EventTypes,
		"EvidenceTypes":   vl.EvidenceTypes,
		"IndicatorStatus": vl.IndicatorStatus,
		"IndicatorTypes":  vl.IndicatorTypes,
		"IndicatorTLPs":   vl.IndicatorTLPs,
		"MalwareStatus":   vl.MalwareStatus,
		"TaskTypes":       vl.TaskTypes,

		"InvestigationKinds":       vl.InvestigationKinds,
		"InvestigationPriorities":  vl.InvestigationPriorities,
		"InvestigationConfidences": vl.InvestigationConfidences,
		"InvestigationOutcomes":    vl.InvestigationOutcomes,
	} {
		lists[name] = []string{}
		for _, item := range items {
			lists[name] = append(lists[name], item.Name)
		}
	}

	return mcpObject{"ValueLists": lists, "CustomAttributes": custom}, nil
}

func (m *mcpServer) listRecords(typ mcpType) func(context.Context, mcpObject) (any, error) {
	return func(ctx context.Context, args mcpObject) (any, error) {
		path := "/cases/" + args["case_id"].(string) + "/" + typ.name + "/"
		if typ.name == "comments" {
			kind, _ := args["kind"].(string)
			oid, _ := args["object_id"].(string)
			if !isPathSegment(kind) || !isPathSegment(oid) {
				return nil, errors.New("kind or object_id is missing or invalid")
			}
			path += kind + "/" + oid + "/"
		}

		list := []mcpObject{}
		if err := m.get(ctx, path, &list); err != nil {
			return nil, err
		}
		return page(list, args, typ.search)
	}
}

// page applies the filters and paging arguments of a list tool.
func page(list []mcpObject, args mcpObject, search []string) (any, error) {
	limit, err := intArg(args, "limit", 50, 1)
	if err != nil {
		return nil, err
	}
	offset, err := intArg(args, "offset", 0, 0)
	if err != nil {
		return nil, err
	}

	keep := []func(mcpObject) bool{}
	for arg, field := range map[string]string{"type": "Type", "status": "Status", "flagged": "Flagged", "done": "Done"} {
		want, ok := args[arg]
		if !ok {
			continue
		}
		switch want.(type) {
		case string, bool:
		default:
			return nil, fmt.Errorf("invalid %s", arg)
		}
		keep = append(keep, func(obj mcpObject) bool { return obj[field] == want })
	}

	for _, arg := range []string{"from", "to"} {
		v, ok := args[arg]
		if !ok {
			continue
		}
		s, _ := v.(string)
		bound, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, fmt.Errorf("invalid %s, expected an RFC3339 timestamp", arg)
		}
		keep = append(keep, func(obj mcpObject) bool {
			s, _ := obj["Time"].(string)
			t, err := time.Parse(time.RFC3339Nano, s)
			if arg == "from" {
				return err == nil && !t.Before(bound)
			}
			return err == nil && !t.After(bound)
		})
	}

	if v, ok := args["search"]; ok {
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("invalid search")
		}
		needle := strings.ToLower(s)
		keep = append(keep, func(obj mcpObject) bool { return matches(obj, search, needle) })
	}

	list = slices.DeleteFunc(list, func(obj mcpObject) bool {
		return slices.ContainsFunc(keep, func(fn func(mcpObject) bool) bool { return !fn(obj) })
	})

	total := len(list)
	start := min(offset, total)
	end := start + min(limit, total-start)
	return mcpObject{"records": list[start:end], "total": total}, nil
}

// matches reports whether one of the text fields or custom attributes of obj
// contains the lower case needle.
func matches(obj mcpObject, fields []string, needle string) bool {
	contains := func(v any) bool {
		s, ok := v.(string)
		return ok && strings.Contains(strings.ToLower(s), needle)
	}
	for _, field := range fields {
		if contains(obj[field]) {
			return true
		}
		if list, ok := obj[field].([]any); ok && slices.ContainsFunc(list, contains) {
			return true
		}
	}

	custom, _ := obj["Custom"].(map[string]any)
	for _, v := range custom {
		if contains(v) {
			return true
		}
	}
	return false
}

func intArg(args mcpObject, name string, fallback, lowest int) (int, error) {
	v, ok := args[name]
	if !ok {
		return fallback, nil
	}
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || f < float64(lowest) {
		return 0, fmt.Errorf("%s must be an integer of at least %d", name, lowest)
	}
	return int(min(f, math.MaxInt32)), nil
}

// --------------------------------------
// Write tools
// --------------------------------------

// saveCaseFields posts the case fields in args to path and returns the saved case.
func (m *mcpServer) saveCaseFields(ctx context.Context, path string, args mcpObject) (any, error) {
	body := maps.Clone(args)
	delete(body, "case_id")

	w, err := m.request(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	if !w.ok() {
		return nil, w.failure().err()
	}

	kase := mcpObject{}
	if err := w.decode(&kase); err != nil {
		return nil, err
	}
	return dropCaseRecords(kase), nil
}

func (m *mcpServer) updateCase(ctx context.Context, args mcpObject) (any, error) {
	return m.saveCaseFields(ctx, "/cases/"+args["case_id"].(string)+"/edit", args)
}

func (m *mcpServer) createCase(ctx context.Context, args mcpObject) (any, error) {
	return m.saveCaseFields(ctx, "/cases/new", args)
}

func (m *mcpServer) saveRecords(typ mcpType, props mcpProps) func(context.Context, mcpObject) (any, error) {
	return func(ctx context.Context, args mcpObject) (any, error) {
		records, ok := args["records"].([]any)
		if !ok || len(records) < 1 || len(records) > 100 {
			return nil, errors.New("records must be a list of 1 to 100 records")
		}

		cid := args["case_id"].(string)
		results := []any{}
		for _, record := range records {
			saved, err := m.saveRecord(ctx, cid, typ, props, record)
			if err != nil {
				results = append(results, *err)
			} else {
				results = append(results, mcpObject{"record": saved})
			}
		}
		return mcpObject{"results": results}, nil
	}
}

func (m *mcpServer) saveRecord(ctx context.Context, cid string, typ mcpType, props mcpProps, record any) (any, *mcpError) {
	fields, ok := record.(map[string]any)
	if !ok {
		return nil, &mcpError{Error: "record must be an object"}
	}
	if err := rejectUnknown(fields, props); err != nil {
		return nil, &mcpError{Error: err.Error()}
	}

	id := "new"
	if v, ok := fields["ID"]; ok && v != "" {
		if id, ok = v.(string); !ok || !isPathSegment(id) {
			return nil, &mcpError{Error: "invalid ID"}
		}
	}

	body := maps.Clone(fields)
	delete(body, "ID")

	path := "/cases/" + cid + "/" + typ.name + "/"
	if typ.name == "comments" {
		kind, _ := body["Kind"].(string)
		oid, _ := body["ObjectID"].(string)
		if !isPathSegment(kind) || !isPathSegment(oid) {
			return nil, &mcpError{Error: "Kind or ObjectID is missing or invalid"}
		}
		delete(body, "Kind")
		delete(body, "ObjectID")
		path += kind + "/" + oid + "/"
	}

	w, err := m.request(ctx, http.MethodPost, path+id, body)
	if err != nil {
		return nil, &mcpError{Error: err.Error()}
	}
	if !w.ok() {
		failure := w.failure()
		return nil, &failure
	}

	var saved any
	if err := w.decode(&saved); err != nil {
		return nil, &mcpError{Error: err.Error()}
	}
	return saved, nil
}
