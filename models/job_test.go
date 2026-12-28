package models

import (
	"testing"

	"github.com/protengplus/proteng-conductor/internal/validator"

	"github.com/stretchr/testify/assert"
)

func TestValidateLabResult(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		lr := LabResult{
			Total:     3,
			Sequences: []string{"a", "b", "c"},
			Scores:    []float32{1.0, 2.0, 3.0},
		}
		err := lr.Validate()
		assert.Nil(t, err)
	})

	t.Run("invalid length mismatch", func(t *testing.T) {
		lr := LabResult{
			Total:     3,
			Sequences: []string{"a", "b", "c"},
			Scores:    []float32{1.0, 2.0},
		}
		err := lr.Validate()
		assert.NotNil(t, err)
	})

	t.Run("invalid total", func(t *testing.T) {
		lr := LabResult{
			Total:     2,
			Sequences: []string{"a", "b", "c"},
			Scores:    []float32{1.0, 2.0, 3.0},
		}
		err := lr.Validate()
		assert.NotNil(t, err)
	})
}

func TestValidateJob(t *testing.T) {
	validator.Init()

	t.Run("valid", func(t *testing.T) {
		job := Job{
			Name:         "test",
			StageId:      1,
			UserId:       "test",
			LabResult:    LabResult{Total: 3, Sequences: []string{"a", "b", "c"}, Scores: []float32{1.0, 2.0, 3.0}},
			Options:      map[string]interface{}{"a": 1},
			Artifacts:    map[string]Artifact{"a": {BucketName: "test", Path: "test", Url: "test"}},
			Meta:         []string{"test"},
			InputProtein: "test",
			RunType:      "auto",
		}
		err := job.Validate(true)
		assert.Nil(t, err)
	})

	t.Run("invalid lab result", func(t *testing.T) {
		job := Job{
			Name:         "test",
			StageId:      1,
			UserId:       "test",
			Options:      map[string]interface{}{"a": 1},
			InputProtein: "test",
		}
		err := job.Validate(true)
		assert.NotNil(t, err)
	})

	t.Run("invalid name", func(t *testing.T) {
		job := Job{
			StageId:      1,
			UserId:       "test",
			Options:      map[string]interface{}{"a": 1},
			InputProtein: "test",
		}
		err := job.Validate(false)
		assert.NotNil(t, err)
	})

	t.Run("invalid stage id", func(t *testing.T) {
		job := Job{
			StageId:      4,
			Name:         "test",
			UserId:       "test",
			Options:      map[string]interface{}{"a": 1},
			InputProtein: "test",
		}
		err := job.Validate(false)
		assert.NotNil(t, err)
	})

	t.Run("invalid user id", func(t *testing.T) {
		job := Job{
			StageId:      1,
			Name:         "test",
			Options:      map[string]interface{}{"a": 1},
			InputProtein: "test",
		}
		err := job.Validate(false)
		assert.NotNil(t, err)
	})

	t.Run("invalid input protein", func(t *testing.T) {
		job := Job{
			StageId: 1,
			Name:    "test",
			UserId:  "test",
			Options: map[string]interface{}{"a": 1},
		}
		err := job.Validate(false)
		assert.NotNil(t, err)
	})

	t.Run("no evaluation plugins keeps a job valid", func(t *testing.T) {
		job := Job{
			Name:         "test",
			UserId:       "test",
			Options:      map[string]interface{}{"a": 1},
			InputProtein: "test",
			RunType:      "auto",
		}
		err := job.Validate(false)
		assert.Nil(t, err)
	})

	t.Run("invalid empty evaluation plugin name", func(t *testing.T) {
		job := Job{
			Name:              "test",
			UserId:            "test",
			Options:           map[string]interface{}{"a": 1},
			InputProtein:      "test",
			RunType:           "auto",
			EvaluationPlugins: []string{""},
		}
		err := job.Validate(false)
		assert.NotNil(t, err)
	})
}

func TestLabResultIsEmpty(t *testing.T) {
	t.Run("no rows", func(t *testing.T) {
		assert.True(t, LabResult{}.IsEmpty())
	})

	t.Run("rows from an upload", func(t *testing.T) {
		lr := LabResult{Total: 1, Sequences: []string{"AAA"}, Scores: []float32{1}}
		assert.False(t, lr.IsEmpty())
	})

	t.Run("a wrong total is a mismatch, not an empty result", func(t *testing.T) {
		lr := LabResult{Total: 0, Sequences: []string{"AAA"}, Scores: []float32{1}}
		assert.False(t, lr.IsEmpty())
	})
}

func TestValidateLabResultSources(t *testing.T) {
	base := LabResult{Total: 2, Sequences: []string{"AAA", "CCC"}, Scores: []float32{1, 2}}

	t.Run("valid sources", func(t *testing.T) {
		lr := base
		lr.Sources = []string{SourceUpload, SourceLibrary}
		assert.Nil(t, lr.Validate())
	})

	t.Run("sources are optional", func(t *testing.T) {
		assert.Nil(t, base.Validate())
	})

	t.Run("sources length mismatch", func(t *testing.T) {
		lr := base
		lr.Sources = []string{SourceUpload}
		assert.NotNil(t, lr.Validate())
	})

	t.Run("unknown source", func(t *testing.T) {
		lr := base
		lr.Sources = []string{SourceUpload, "other"}
		assert.NotNil(t, lr.Validate())
	})

	t.Run("duplicate sequences ignore case", func(t *testing.T) {
		lr := LabResult{Total: 3, Sequences: []string{"aaa", "CCC", "AAA"}, Scores: []float32{1, 2, 3}}
		assert.Equal(t, []string{"AAA"}, lr.RepeatedSequences())
		assert.NotNil(t, lr.Validate())
	})
}
