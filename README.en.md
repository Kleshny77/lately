# Lately

[Русский](README.md) · **English**

**Lately is a personal food diary.** I’m building it as my thesis project. It connects meals, purchases, and dishes you cook, so you can see what adds up to your daily totals.

## What you can try

- Browse your food history, check daily totals, and correct portion sizes.
- Use the API to track purchases and remaining stock, record a dish you cooked, and log the portion you actually ate.
- View a 7- or 30-day nutrient report on the web and export a week of food history as CSV.
- Open previously loaded food history in the iOS app while the demo server is offline.
- Use an MCP client to read a meal entry and correct its portion with write permission.

Lately is in active development. You can explore the food history in a local demo with fictional data.

The server uses Go and PostgreSQL. The web client uses React and TypeScript. The iOS and Android clients share Kotlin Multiplatform code and use SwiftUI and Jetpack Compose for their interfaces.

[Local setup and tests](docs/development.en.md)

[Contributing](CONTRIBUTING.md)

## License

Lately's code and documentation are available under the [MIT License](LICENSE). See [third-party notices](THIRD_PARTY_NOTICES.md) for material covered by other terms.
