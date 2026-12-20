### Changed

- Organize no longer writes a full database archive before it runs. On prod, organize runs after almost every scan batch, so the first pass more than six hours after the last archive spent about 40 minutes writing an 18 GB archive. During that time every other organize failed its backup and ran without one anyway. The daily scheduled archive is still taken. A quick restore point for each run, with a restore option, is coming as a separate change.
