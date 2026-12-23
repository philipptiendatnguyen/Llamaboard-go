---
name: audit
description: Look for security problems in the changes or in the whole project
argument-hint: "[path]"
context: fork
allowed-tools: Read, Glob, Grep, Bash, Task
---
Audit the security of this project. Edit nothing and attack nothing.

Where to look: $ARGUMENTS
If that is empty, start with the uncommitted changes, then the places where data from outside comes in.

1. Find the entry points: requests, files, environment, command lines, messages, dependencies.
2. Follow the data from there. Look for injection (SQL, shell, HTML, paths, templates), missing checks of rights, secrets in code or logs, unsafe deserialization, requests to addresses a user controls, weak cryptography, and files or ports open to others.
3. For every finding, show the path from the input to the harm in the code. Drop what you cannot show.

Reply with a table: severity, file:line, problem, how it could be used, fix. Then say what you did not look at.
