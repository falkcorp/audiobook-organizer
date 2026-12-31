### Fixed

- Writing tags to a book that lists copies of its files no longer makes it play
  every copy. The copies got different track numbers, so the app stopped seeing
  them as copies, and a 4 hour book became 12 hours. A copy now gets the same
  number and title as its original.
- The tag writer of the released app stores tags in a fixed order. It used a random
  order, so two identical files given the same tags no longer had the same checksum.
