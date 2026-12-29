// file: internal/metadata/folder_scripts_test.go
// guid: f28186a0-0aec-4c17-bfa5-3f82fa9b7130

package metadata

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// An author folder is read in every script, and LegacyFolderParse still
// answers as it did when only A to Z started a name.
func TestExtractMetadataFromFolder_AuthorScripts(t *testing.T) {
	for _, author := range []string{"Émile Zola", "Øyvind Torseter", "Александр Пушкин", "Νίκος Καζαντζάκης", "გიორგი ბაქრაძე", "Լևոն Խեչոյան", "村上 春樹", "محمد علي"} {
		path := "/srv/library/" + author + "/The Example/The Example"
		fm, err := ExtractMetadataFromFolderWith(path, NameEvidence{})
		assert.NoError(t, err)
		assert.Equal(t, []string{author}, fm.Authors)
		assert.Equal(t, "The Example", fm.Title)
		assert.Empty(t, LegacyFolderParse(path).Authors, author)
		fm, err = ExtractMetadataFromFolderWith("/srv/library/The Example - "+author, NameEvidence{})
		assert.NoError(t, err)
		assert.Equal(t, []string{author}, fm.Authors)
		assert.Equal(t, "The Example", fm.Title)
	}
	for _, folder := range []string{"Научная фантастика", "Мастер и Маргарита", "Éditions du soleil"} {
		fm, err := ExtractMetadataFromFolderWith("/srv/library/"+folder+"/The Example/The Example", NameEvidence{})
		assert.NoError(t, err)
		assert.Empty(t, fm.Authors, folder)
	}
}
