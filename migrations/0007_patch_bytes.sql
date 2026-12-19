-- A patch is bytes, not text: git diffs files it takes for text byte for byte,
-- and those may not be valid UTF-8 (a PDF, a Latin-1 file).
ALTER TABLE attempts ALTER COLUMN patch TYPE bytea USING convert_to(patch, 'UTF8');
