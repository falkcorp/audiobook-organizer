### Fixed

- A Repairs fixer's task kind, once core registers it at the F5-18 flip (dark until then, so the running binary is unchanged), now decides who may read its runs by library.view plus the fixer's own permissions, as HEAD's route did, and not by the fixer's permissions alone. Before this change a holder of the fixer's permissions without library.view could have read every registered fixer's runs. The rule a live definition carries is now the same one the M4 import stamps for the kind's imported runs, and a test compares the two for every fixer.
