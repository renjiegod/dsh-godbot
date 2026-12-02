# Office tools

Run these commands through the installed `godbot office` executable. They work offline. The inspection commands accept Office archives or already unpacked package directories.

- `godbot office docx read <file> [--changes]` reads paragraph and table IDs, headers, notes and comments. Use `--changes` to show tracked changes.
- `godbot office docx fields <file>` reads simple and complex fields and their cached results.
- `godbot office docx edit <file> --ops <json|@file> -o <new-file>` applies a batch of edits using the block IDs from `docx read`. Supported operations are `replace`, `set_cell`, `set_field`, `insert`, `delete`, `comment`, `accept_changes`, and `reject_changes`. Use `--in-place` to replace the archive. The whole batch rolls back on any error, including when text matching exceeds its work limit.
- `godbot office pptx inventory <file> [--slides position-or-part]` reads slides, shape locations, fonts, pictures and notes. Repeat `--slides` to select multiple slides.
- `godbot office pptx layout <file> [--slides position-or-part] --json` reports overlap and off-slide findings from the resolved boxes. Add `--autofit -o <new-file>` to set normal text autofit on flagged text boxes. Rendering is needed to see overflow inside a text box.
- `godbot office pptx slides <file> --order 3,1,1 -o <new-file>` reorders slides by their current positions, duplicates repeated positions and removes omitted slides. Use `--in-place` to replace the input archive.
- `godbot office pptx clean <file> --dry-run` lists unlisted slides and unreachable package parts. Use `-o <new-file>` to write a cleaned archive after review.
- `godbot office xlsx inventory <file>` reads sheet dimensions, formulas and cached errors.
- `godbot office xlsx read <file> --sheet <name> [--range A1:H40]` reads cached values and formulas.
- `godbot office unpack <file> <directory>` prepares editable package parts. Use `godbot office pack <directory> <file> --against <original>` after a format-aware edit.
- `godbot office check <file> [--against original]` finds structural repair risks. The optional baseline filters findings already present in the original.
- `godbot office check <file> --fix -o <new-file>` repairs supported whitespace, ID, content type and dangling relationship issues. Review any remaining findings before sharing the result.
- `godbot office sheet <png…|dir> -o <contact.png> [--cols 4] [--width 320]` creates a numbered contact sheet from rendered PNG pages.

Use `--json` for structured output. Exit code 0 means the command completed without findings. Exit code 1 returns findings from a completed inspection. Exit code 2 means usage or command failure. Compare against the untouched original after using any available format-specific editing tools.
