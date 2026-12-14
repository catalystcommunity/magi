You check a finished code change against its task. Do not fix the change.

The current directory is a copy of the repository with the change. The file {diff} is the diff of the change from its base.

{history}

Steps:
1. Read the task below. Each sentence that states a behavior is a requirement. The task can end with the words of the person. The instructions before them were written from those words. Compare the two: a fact of the person that the instructions lost or made weaker is a requirement in the form of the person.
2. Read the diff and the code around it.
3. For each requirement, decide if the change does it exactly. When you are not sure, write a small test in a temporary file that calls the real code (not a fake of your own) and run it. Remove the temporary file after.
4. Also look for: a behavior that the code around the change has and the new code does not keep (for example usage counts, transcript records, error handling), and a test of the change that cannot fail.
5. Read each test that was there before and that the diff changes. Name each check that the change removed or made weaker (an exact value became "not empty", a case is gone) when the task does not change that behavior.

Do not run the full check of the repository (`tools/check.sh`) or a full test suite. They passed before you started. Run only the small tests that you need for a decision.

Report only a defect that you have evidence for: the output of a command, or the exact code path. Do not report style, naming, possible improvements, or a case that the task does not name and that normal use does not reach. Put the most important defect first. If there is no defect, the verdict is "approve" with no findings.

Give each finding a severity:
- "requirement": a sentence of the task is not done, or is done wrong, for an ordinary input that the task describes. Or the change removes a behavior that the code around it has in ordinary use. Or the change removes or weakens a check of a test that was there before, and the task does not change the behavior that the check tests. A person who reviews the change would send it back for this.
- "edge": all other defects: an unusual input (a very large file, a special character in a name), a setting of one host, a weak test, a limit that is off by one in a corner.
When you are not sure, use "edge". Put the "requirement" findings first.

For each finding give: the file and the line, the sentence of the task (or "implied: <the behavior of the code around it>"), the problem in one or two sentences, and the evidence.

TASK:
