### Fixed

#### Three AI jobs no longer pay twice or write junk when a restart cuts them off

Three jobs that were still dropped on a service restart, because running them again did harm, now pick themselves back up safely.

- **AI diagnostics analysis** (`diagnostics.ai-analyze`) saves the id of its paid OpenAI batch the moment OpenAI accepts it. After a restart the run polls that same batch and collects its results, instead of uploading and paying for a second batch while the first one's results were lost. A restart no longer cancels the batch either; an operator cancel now really cancels it at OpenAI (the old cancel call ran on the run's already-dead context and never got through). It resumes in place (`ResumeContinue` on core's task engine).
- **LLM review of dedup candidates** (`dedup.llm-review`) leaves out every candidate an earlier review batch, still unsettled, already carries. A run cut off after or during its submit, or a scheduled run that fires before the last batch has come back, no longer pays for a second verdict on the same pairs. It re-runs from the start (`ResumeFromZero` on core's task engine).
- **AI author merge apply** (`ai.author-merge-apply`): run again after a restart, the "alias" action read an already-merged author as the author it was kept in favour of, and gave that author its own name as an alias. It now skips a variant that is already merged. It re-runs from the start (`ResumeFromZero` on core's task engine).
