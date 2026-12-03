package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

// Fingerprints independently recorded from the pre-existing migration definitions
// using the locked SQLite implementation. This pins the actual schema, including
// constraints, indices and triggers; do not rewrite older versions when adding
// a new migration. The old schema identity is part of archive recovery.
func TestCatalogueSchemaRegistry(t *testing.T) {
	want := map[int]string{
		2:  "f315d4bf31f410470d8be417c4b19a6c9c65ae20bc0eb2e7c79f4df6d2d4b5bc",
		3:  "24b1f46151f3a20f54312a7b929106b102e98a7c80095df2562f2f7e81e6c2fd",
		4:  "e091905d62a181161f7771f39e804d99bc3555b0baebbf0b89885ede40cc2aa9",
		5:  "9afa3b38c5837f4da62e40ac2bbc93649c92f2db8b4e6868d7bc2f72555b6167",
		6:  "ababd7a78ac743242f47f32a1a471a65af8f7a66de834de442e88c7b5608c7d4",
		7:  "bd0e9fd8e9ea48bf6f281bbedf19161c27c535aad5b4a333b2ebde522a6bef79",
		8:  "7024ee1eb1faf230385588f778986d3c4515c2d9dd1e53012211b281161c199c",
		9:  "7d6f82f008360af908ccc8d5ffd300be4dbbfed23b91f8f2662f52830b7cf948",
		10: "9e8251947b3f32869b9299fe69de3c1eb2e1763be93d681562d2d0c721c147f2",
		11: "e8e1654dbffc6144618c406881befb8fadd5020676f396473165e4e210fc451f",
		12: "9f61f62155dbb868ca75a42f805614db3a43aca24868eff434e1e6d504c52328",
		13: "3423c56f5212cf592a53bccf2aa32e15a05d87f8b18f7a4ecb04edda8989a7cf",
		14: "c3dccca402c3f307b2acc423581c3f31ba884109bad888858ac19199468867da",
		15: "8ee90938be0a3cc76c2fd1bd2560471b38803b611fd2cc4fd7c8ed14a1cc94df",
		16: "5893d407a05e10b125cbd009d76be4c962fe974c806a438e85722079d6fdec6f",
		17: "e51ae9d7fc4326ad19302de7a83c4a890fb84523161010a97a66c91c0da2b4c7",
		18: "d1115c1063642fe40ea188ac01af11dbc5978ccf1b149477c5d5e75abe7caa67",
	}
	ctx := context.Background()
	if len(want) != catalogueVersion-1 {
		t.Fatal("schema fixture inventory does not cover every supported version")
	}
	for version := 2; version <= catalogueVersion; version++ {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			got, err := buildExpectedSchemaDigest(ctx, version)
			catMust(t, err)
			if got != want[version] {
				t.Fatalf("schema identity changed for version %d: %s", version, got)
			}
		})
	}
	// Verify the same initializer with the actual on-disk connection policy,
	// rather than assuming the in-memory fingerprint construction suffices.
	r, _, _ := syntheticArchive(t)
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
		got, err := schemaDigest(ctx, conn)
		if err != nil || got != want[catalogueVersion] {
			t.Fatalf("initialized schema differs: %s %v", got, err)
		}
		return nil
	}))
	catMust(t, r.catalogue.fullIntegrity(ctx))
	for _, version := range []int{-1, 0, 1, catalogueVersion + 1} {
		if _, err := buildExpectedSchemaDigest(ctx, version); !errors.Is(err, errCatalogue) {
			t.Fatalf("unsupported schema %d: %v", version, err)
		}
		if err := applyCatalogueSchema(ctx, nil, version); !errors.Is(err, errCatalogue) {
			t.Fatalf("unsupported initialization %d: %v", version, err)
		}
	}
	for from := 2; from < catalogueVersion; from++ {
		name, err := catalogueUpgradeBackupName(from, from+1)
		catMust(t, err)
		if name != fmt.Sprintf("catalogue-v%d-to-v%d", from, from+1) {
			t.Fatalf("backup path changed for version %d", from)
		}
	}
	for _, version := range []int{-1, 0, 1, catalogueVersion + 1} {
		if _, err := catalogueUpgradeBackupName(version, version+1); !errors.Is(err, errUpgradeSchema) {
			t.Fatalf("invalid upgrade source %d: %v", version, err)
		}
	}
}
