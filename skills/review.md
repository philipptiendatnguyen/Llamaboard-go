---
name: review
description: Review the changes in the working tree, a branch or a pull request
argument-hint: "[file, branch or pull request number]"
context: fork
allowed-tools: Read, Glob, Grep, Bash, Task
---
Review a change. Edit nothing.

What to review: $ARGUMENTS
If that is empty, take the uncommitted changes (git diff HEAD, and new files from git status). If there are none, take the last commit. A number is a pull request: use the pr tool.

1. Read the diff, then the code around each change and its callers. The diff alone hides most bugs.
2. Look for wrong logic, missing error handling, races, broken callers, security holes, lost data and missing tests for risky code. Leave out matters of taste.
3. Check each finding against the code before you report it. Drop what you cannot support.

Reply with the findings, most severe first. For each: file:line, what goes wrong with which input, and the fix in a sentence. If you find nothing, say so and name what you checked.
