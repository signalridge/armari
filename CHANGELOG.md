# Changelog

## [0.3.0](https://github.com/signalridge/armari/compare/v0.2.1...v0.3.0) (2026-12-21)


### Features

* **library:** add library rename and delete management ([#11](https://github.com/signalridge/armari/issues/11)) ([47600bf](https://github.com/signalridge/armari/commit/47600bf5dba95f6ddac037670b51930fd4160c97))

## [0.2.1](https://github.com/signalridge/armari/compare/v0.2.0...v0.2.1) (2026-12-20)


### Bug Fixes

* resolve search, CLI, daemon, and parser issues ([#9](https://github.com/signalridge/armari/issues/9)) ([f66a2bf](https://github.com/signalridge/armari/commit/f66a2bf3f117f4b7da30087acb3592e00a47801c))

## [0.2.0](https://github.com/signalridge/armari/compare/v0.1.5...v0.2.0) (2026-12-19)


### Features

* paper-level index and five-tool agentic RAG ([bbe0205](https://github.com/signalridge/armari/commit/bbe0205b3046db8d327ef0675e1ce9bc199a2622))
* **search:** fix 116k query perf, RRF calibration, negation, multi-query concurrency, and eval gates ([99fbff9](https://github.com/signalridge/armari/commit/99fbff9a420ead35ca1f2e0dfe6c339ebc0e694e))


### Bug Fixes

* **p0:** add covering-index reconcile predicate, filter rotated arXiv watermarks, and harden bookmark matching ([3920909](https://github.com/signalridge/armari/commit/3920909046224730a55e5939f58bd50e32813911))
* **parse:** resolve U+0002 hyphens, thick-PDF fallback, narrow gutters, title/heading/table/ref quality ([5eed71d](https://github.com/signalridge/armari/commit/5eed71da06c331e67e724d58f7421f6a5794d41c))
* **pipeline,wire,store,ops:** persist parse failures, stream CSV sync, harden offline rebuild and restore ([5f1b758](https://github.com/signalridge/armari/commit/5f1b7585ea58b32abfbeddee188ed5182730ad60))
* resolve pre-landing review findings across privacy, locking, parser, search, and offline sync ([d008118](https://github.com/signalridge/armari/commit/d0081183b2750b41a3acc3e9eb7ad6284f46be00))
* **ui:** isolate appStore toasts in settings unit tests ([#4](https://github.com/signalridge/armari/issues/4)) ([d39ddaa](https://github.com/signalridge/armari/commit/d39ddaaf2ea9ac2a970156c162ebdb470ba7675f))
* **wire:** guard bodyReadDB teardown under c.mu to fix concurrent close race ([9d01fc6](https://github.com/signalridge/armari/commit/9d01fc62ec1cdebe78876a987f57d33021b226d5))


### Performance

* **search,vindex:** add 116k gate harness, fix ok-doc count scan and L2 Unicode hot paths ([509d992](https://github.com/signalridge/armari/commit/509d992e05d59aedf0b590e277730b2a76e7c91e))

## [0.1.5](https://github.com/signalridge/armari/compare/v0.1.4...v0.1.5) (2026-12-15)


### Bug Fixes

* **reader:** scale PDF canvas immediately during zoom and coalesce renders ([dca9598](https://github.com/signalridge/armari/commit/dca9598125c1365ebf9b9bfef92eaa3cb8ba50e9))
