package prompts_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/prompts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEveryPromptRenders(t *testing.T) {
	findings := []prompts.ReviewFinding{
		{Number: 31, Severity: "critical", Where: "where-a", What: "what-b", Why: "why-c"},
		{Number: 32, Severity: "minor", Where: "where-d", What: "what-e", Why: "why-f"},
	}
	found := []string{"31", "where-a", "what-b", "why-c", "32", "where-d", "what-e", "why-f"}
	// A finding without its fields, in data that has every other field.
	partial := struct {
		Title, Body, DiffFile, FixDiffFile string
		Findings                           []struct{ Number int }
		Images                             []string
	}{Findings: []struct{ Number int }{{Number: 1}}}
	// A comment with its body alone.
	bodyOnly := struct{ Comments []struct{ Body string } }{Comments: []struct{ Body string }{{Body: "body"}}}

	pr := engine.PullRequestData{
		TaskID: 4242, TaskTitle: "title-33", TaskBody: "body-34", Summary: "summary-35", WhereToLook: []string{"where-36"},
		Assumptions: []string{"assumption-37"}, VerifyCommand: "verify-38", ReviewFailed: "failed-39", Model: "model-40",
		Effort: "effort-41", Duration: time.Hour,
		Flagged: engine.Flagged{Workflows: []string{"workflow-42"}, Instructions: []string{"instruction-43"}, Large: []string{"large-44"}},
		Open:    []engine.Finding{{Severity: "important", Where: "where-45", What: "what-46", Why: "why-47"}},
		Minor:   []engine.Finding{{Severity: "minor", Where: "where-48", What: "what-49", Why: "why-50"}},
	}

	tests := []struct {
		name   string
		data   any
		values []string // what the data must put into the prompt
		wrong  []any    // data that must fail besides the ones every prompt with data refuses
	}{
		{name: prompts.Instructions},
		{name: prompts.Work, data: prompts.WorkData{Title: "title-1", Body: "body-2"}, values: []string{"title-1", "body-2"}},
		{name: prompts.Continue},
		{
			name: prompts.FixVerify, data: prompts.FixVerifyData{Command: "command-3", Output: "output-4"},
			values: []string{"command-3", "output-4"},
		},
		{name: prompts.Answer, data: prompts.AnswerData{Answer: "answer-5"}, values: []string{"answer-5"}},
		{name: prompts.Doctor},
		{name: prompts.DoctorResume},
		{name: prompts.Readiness, data: prompts.WorkData{Title: "title-6", Body: "body-7"}, values: []string{"title-6", "body-7"}},
		{name: prompts.Proceed},
		{
			name: prompts.Review,
			data: prompts.ReviewData{
				Title: "title-8", Body: "body-9", Answers: []string{"answer-10"}, Assumptions: []string{"assumption-11"},
				Summary: "summary-12", DiffFile: "/diff-13", VerifyCommand: "verify-21",
			},
			values: []string{"title-8", "body-9", "answer-10", "assumption-11", "summary-12", "/diff-13", "verify-21"},
		},
		{
			name:   prompts.Rereview,
			data:   prompts.RereviewData{Title: "title-14", Body: "body-15", Findings: findings, DiffFile: "/diff-16", FixDiffFile: "/fix-17", VerifyCommand: "verify-22"},
			values: append([]string{"title-14", "body-15", "/diff-16", "/fix-17", "verify-22"}, found...), wrong: []any{partial},
		},
		{name: prompts.FixReview, data: prompts.FixReviewData{Findings: findings}, values: found, wrong: []any{partial}},
		{
			name:   prompts.FixReviewFresh,
			data:   prompts.FixReviewFreshData{Title: "title-18", Body: "body-19", Findings: findings, DiffFile: "/diff-20"},
			values: append([]string{"title-18", "body-19", "/diff-20"}, found...), wrong: []any{partial},
		},
		{name: prompts.FixCI, data: prompts.FixCIData{Logs: "logs-23"}, values: []string{"logs-23"}},
		{
			name: prompts.Comments,
			data: prompts.CommentsData{Comments: []prompts.ReviewComment{
				{Author: "author-24", Path: "path-25", Line: 26, Body: "body-27"},
				{Author: "author-28", Path: "path-29", Body: "body-30"},
				{Author: "author-31", Body: "body-32"},
			}},
			values: []string{"author-24", "path-25", "26", "body-27", "author-28", "path-29", "body-30", "author-31", "body-32"},
			wrong:  []any{bodyOnly},
		},
		{
			name: prompts.PullRequest, data: pr,
			values: []string{
				"4242", "title-33", "body-34", "summary-35", "where-36", "assumption-37", "verify-38", "failed-39", "model-40",
				"effort-41", "workflow-42", "instruction-43", "large-44", "where-45", "what-46", "why-47", "where-48",
				"what-49", "why-50",
			},
		},
		{
			name: prompts.BatchSection, data: engine.BatchSectionData{Position: 57, PullRequestData: pr},
			values: []string{
				"57", "4242", "title-33", "summary-35", "where-36", "assumption-37", "verify-38", "failed-39", "workflow-42",
				"instruction-43", "large-44", "where-45", "what-46", "why-47", "where-48", "what-49", "why-50",
			},
		},
		{
			name: prompts.BatchPullRequest, data: engine.BatchTextData{Name: "name-58", Tasks: 2, Size: 59, Sections: []string{"section-60", "section-61"}},
			values: []string{"name-58", "59", "section-60", "section-61"},
		},
		{name: prompts.Reply, data: prompts.ReplyData{TaskID: 5151, Summary: "summary-52", Changed: true}, values: []string{"5151", "summary-52"}},
		{name: prompts.Reply, data: prompts.ReplyData{TaskID: 5353, Summary: "summary-54"}, values: []string{"5353", "summary-54"}},
		{name: prompts.Reply, data: prompts.ReplyData{TaskID: 6464, Summary: "summary-65", Batch: "name-66"}, values: []string{"6464", "summary-65", "name-66"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := prompts.Render(tt.name, tt.data)
			require.NoError(t, err)
			assert.NotEmpty(t, strings.TrimSpace(got))
			assert.NotContains(t, got, "{{")
			assert.NotContains(t, got, "<no value>")

			for _, v := range tt.values {
				assert.Contains(t, got, v)
			}

			if tt.data == nil {
				return
			}

			// A placeholder the data does not fill is an error, never an empty string.
			for _, wrong := range append([]any{nil, struct{ Other string }{}, map[string]string{}}, tt.wrong...) {
				_, err := prompts.Render(tt.name, wrong)
				assert.Error(t, err, "%#v", wrong)
			}
		})
	}

	t.Run("the reply tells a run that changed the code from one that did not", func(t *testing.T) {
		d := prompts.ReplyData{TaskID: 5555, Summary: "summary-56"}

		unchanged, err := prompts.Render(prompts.Reply, d)
		require.NoError(t, err)

		d.Changed = true

		changed, err := prompts.Render(prompts.Reply, d)
		require.NoError(t, err)
		assert.NotEqual(t, unchanged, changed)
	})

	t.Run("an unknown name", func(t *testing.T) {
		_, err := prompts.Render("result.schema", nil)
		require.Error(t, err)
	})
}

// Each prompt that carries the task lists its images' paths when it has some;
// without images it renders as it did before they existed.
func TestPromptsListImages(t *testing.T) {
	paths := []string{"/images/1-one-57.png", "/images/2-two-58.png"}
	findings := []prompts.ReviewFinding{{Number: 1, Severity: "minor", Where: "where", What: "what", Why: "why"}}

	for _, tt := range []struct {
		name string
		data func(images []string) any
	}{
		{prompts.Work, func(images []string) any { return prompts.WorkData{Title: "title", Body: "body", Images: images} }},
		{prompts.Readiness, func(images []string) any { return prompts.WorkData{Title: "title", Body: "body", Images: images} }},
		{prompts.FixReviewFresh, func(images []string) any {
			return prompts.FixReviewFreshData{Title: "title", Body: "body", Findings: findings, DiffFile: "/diff", Images: images}
		}},
		{prompts.Review, func(images []string) any {
			return prompts.ReviewData{
				Title: "title", Body: "body", Answers: []string{"answer"}, Summary: "summary", DiffFile: "/diff", VerifyCommand: "verify",
				Images: images,
			}
		}},
		{prompts.Rereview, func(images []string) any {
			return prompts.RereviewData{
				Title: "title", Body: "body", Findings: findings, DiffFile: "/diff", FixDiffFile: "/fix", VerifyCommand: "verify",
				Images: images,
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			with, err := prompts.Render(tt.name, tt.data(paths))
			require.NoError(t, err)

			without, err := prompts.Render(tt.name, tt.data(nil))
			require.NoError(t, err)

			empty, err := prompts.Render(tt.name, tt.data([]string{}))
			require.NoError(t, err)
			assert.Equal(t, without, empty)

			added := strings.Join(inserted(t, with, without), "")
			for _, p := range paths {
				assert.Contains(t, added, p)
			}
		})
	}
}

// The work and readiness prompts of a task of a batch place it in the batch:
// its name, the task's position and the batch's size, and the titles of the
// tasks before it, in lines of their own after the task's.
func TestPromptsPlaceATaskInItsBatch(t *testing.T) {
	for _, name := range []string{prompts.Work, prompts.Readiness} {
		t.Run(name, func(t *testing.T) {
			plain := prompts.WorkData{Title: "title", Body: "body", Images: []string{"/images/1-one-59.png"}}

			without, err := prompts.Render(name, plain)
			require.NoError(t, err)

			for _, tt := range []struct {
				batch  prompts.BatchData
				values []string
			}{
				{prompts.BatchData{Name: "batch-60", Position: 37, Size: 41, Before: []string{"title-61", "title-62"}}, []string{"batch-60", "37", "41", "title-61", "title-62"}},
				{prompts.BatchData{Name: "batch-63", Position: 1, Size: 43}, []string{"batch-63", "43"}},
			} {
				in := plain
				in.Batch = &tt.batch

				with, err := prompts.Render(name, in)
				require.NoError(t, err)

				added := strings.Join(inserted(t, with, without), "")
				for _, v := range tt.values {
					assert.Contains(t, added, v)
				}
			}
		})
	}
}

// inserted is what with holds and without lacks, which must be one run of
// whole lines: what is inserted changes no other line.
func inserted(t *testing.T, with, without string) []string {
	t.Helper()

	w, o := strings.SplitAfter(with, "\n"), strings.SplitAfter(without, "\n")

	head := 0
	for head < len(o) && head < len(w) && w[head] == o[head] {
		head++
	}

	tail := 0
	for tail < len(o)-head && tail < len(w)-head && w[len(w)-1-tail] == o[len(o)-1-tail] {
		tail++
	}

	require.Equal(t, len(o), head+tail, "lines besides the inserted ones differ")

	return w[head : len(w)-tail]
}

func TestResultSchemaIsValidJSON(t *testing.T) {
	raw := prompts.ResultSchema()
	require.True(t, json.Valid(raw))

	type array struct {
		Type  string
		Items struct{ Type string }
	}

	var schema struct {
		Type       string
		Required   []string
		Properties struct {
			Status                 struct{ Enum []string }
			Title, Summary         struct{ Type string }
			Assumptions, Questions array
			WhereToLook            array `json:"where_to_look"`
		}
		If struct {
			Properties struct{ Status struct{ Const string } }
		}
		Then struct {
			Required   []string
			Properties struct {
				Questions struct {
					Type     string
					MinItems int
				}
			}
		}
	}

	require.NoError(t, json.Unmarshal(raw, &schema))
	assert.Equal(t, "object", schema.Type)
	assert.Equal(t, []string{"status"}, schema.Required)
	assert.ElementsMatch(t, []string{"done", "blocked", "failed"}, schema.Properties.Status.Enum)
	assert.Equal(t, "string", schema.Properties.Title.Type)
	assert.Equal(t, "string", schema.Properties.Summary.Type)

	for _, a := range []array{schema.Properties.Assumptions, schema.Properties.Questions, schema.Properties.WhereToLook} {
		assert.Equal(t, "array", a.Type)
		assert.Equal(t, "string", a.Items.Type)
	}

	assert.Equal(t, "blocked", schema.If.Properties.Status.Const, "the condition is a blocked status")
	assert.Equal(t, []string{"questions"}, schema.Then.Required)
	assert.Equal(t, "array", schema.Then.Properties.Questions.Type)
	assert.Equal(t, 1, schema.Then.Properties.Questions.MinItems)

	raw[0] = 'x'

	assert.True(t, json.Valid(prompts.ResultSchema()), "every call returns its own copy")
}

func TestReadinessSchemaIsValidJSON(t *testing.T) {
	raw := prompts.ReadinessSchema()
	require.True(t, json.Valid(raw))

	var schema struct {
		Required   []string
		Properties struct {
			Status    struct{ Enum []string }
			Questions struct {
				Type  string
				Items struct {
					Type       string
					Required   []string
					Properties map[string]struct{ Type string }
				}
			}
		}
		If struct {
			Properties struct{ Status struct{ Const string } }
		}
		Then struct {
			Required   []string
			Properties struct {
				Questions struct{ MinItems int }
			}
		}
	}

	require.NoError(t, json.Unmarshal(raw, &schema))
	assert.Equal(t, []string{"status"}, schema.Required)
	assert.ElementsMatch(t, []string{"ready", "blocked"}, schema.Properties.Status.Enum)

	items := schema.Properties.Questions.Items
	assert.Equal(t, "array", schema.Properties.Questions.Type)
	assert.Equal(t, "object", items.Type, "each question is a pair")
	assert.ElementsMatch(t, []string{"question", "suggested_answer"}, items.Required)

	for _, k := range []string{"question", "suggested_answer"} {
		assert.Equal(t, "string", items.Properties[k].Type, k)
	}

	assert.Equal(t, "blocked", schema.If.Properties.Status.Const)
	assert.Equal(t, []string{"questions"}, schema.Then.Required)
	assert.Equal(t, 1, schema.Then.Properties.Questions.MinItems, "blocked asks at least one question")

	raw[0] = 'x'

	assert.True(t, json.Valid(prompts.ReadinessSchema()), "every call returns its own copy")
}

// finding is the shape of a finding in the review schemas.
type finding struct {
	Type       string
	Required   []string
	Properties struct {
		Severity         struct{ Enum []string }
		Where, What, Why struct{ Type string }
	}
}

func assertFinding(t *testing.T, f finding) {
	t.Helper()

	assert.Equal(t, "object", f.Type)
	assert.ElementsMatch(t, []string{"severity", "where", "what", "why"}, f.Required)
	assert.ElementsMatch(t, []string{"critical", "important", "minor"}, f.Properties.Severity.Enum)

	for _, p := range []struct{ Type string }{f.Properties.Where, f.Properties.What, f.Properties.Why} {
		assert.Equal(t, "string", p.Type)
	}
}

func TestReviewSchemaIsValidJSON(t *testing.T) {
	raw := prompts.ReviewSchema()
	require.True(t, json.Valid(raw))

	type verdict struct {
		Type       string
		Required   []string
		Properties struct {
			Pass   struct{ Type string }
			Reason struct{ Type string }
		}
	}

	var schema struct {
		Type       string
		Required   []string
		Properties struct {
			Asked, Built verdict
			Findings     struct {
				Type  string
				Items finding
			}
		}
	}

	require.NoError(t, json.Unmarshal(raw, &schema))
	assert.Equal(t, "object", schema.Type)
	assert.ElementsMatch(t, []string{"asked", "built", "findings"}, schema.Required)

	for _, v := range []verdict{schema.Properties.Asked, schema.Properties.Built} {
		assert.Equal(t, "object", v.Type)
		assert.ElementsMatch(t, []string{"pass", "reason"}, v.Required)
		assert.Equal(t, "boolean", v.Properties.Pass.Type)
		assert.Equal(t, "string", v.Properties.Reason.Type)
	}

	assert.Equal(t, "array", schema.Properties.Findings.Type)
	assertFinding(t, schema.Properties.Findings.Items)

	raw[0] = 'x'

	assert.True(t, json.Valid(prompts.ReviewSchema()), "every call returns its own copy")
}

func TestRereviewSchemaIsValidJSON(t *testing.T) {
	raw := prompts.RereviewSchema()
	require.True(t, json.Valid(raw))

	var schema struct {
		Type       string
		Required   []string
		Properties struct {
			Verdicts struct {
				Type  string
				Items struct {
					Type       string
					Required   []string
					Properties struct {
						Finding, Addressed, Evidence struct{ Type string }
					}
				}
			}
			Breakage struct {
				Type  string
				Items finding
			}
		}
	}

	require.NoError(t, json.Unmarshal(raw, &schema))
	assert.Equal(t, "object", schema.Type)
	assert.ElementsMatch(t, []string{"verdicts", "breakage"}, schema.Required)

	v := schema.Properties.Verdicts
	assert.Equal(t, "array", v.Type)
	assert.Equal(t, "object", v.Items.Type)
	assert.ElementsMatch(t, []string{"finding", "addressed", "evidence"}, v.Items.Required)
	assert.Equal(t, "integer", v.Items.Properties.Finding.Type)
	assert.Equal(t, "boolean", v.Items.Properties.Addressed.Type)
	assert.Equal(t, "string", v.Items.Properties.Evidence.Type)

	assert.Equal(t, "array", schema.Properties.Breakage.Type)
	assertFinding(t, schema.Properties.Breakage.Items)

	raw[0] = 'x'

	assert.True(t, json.Valid(prompts.RereviewSchema()), "every call returns its own copy")
}
