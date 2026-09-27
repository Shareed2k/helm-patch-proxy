package chartproxy

// PatchSpec is one git-style diff applied to the pristine upstream chart files.
type PatchSpec struct {
	File     string `yaml:"file"`
	Required bool   `yaml:"required"`
	data     []byte
}
