#if DEBUG
import HistoryCore
import SwiftUI

struct FoodDayDemoScreen: View {
    private struct Request: Equatable {
        let day: String
        let refresh: Int
    }

    private struct Response {
        let request: Request
        let result: FoodDaySummaryResult?
    }

    let presenter: HistoryPresenter
    @Environment(\.dismiss) private var dismiss
    @State private var selection = Date.now
    @State private var refresh = 0
    @State private var response: Response?

    private var calendar: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = .autoupdatingCurrent
        return calendar
    }

    var body: some View {
        let request = Request(day: serverDay, refresh: refresh)
        let loading = response?.request != request
        NavigationStack {
            Form {
                DatePicker("Дата", selection: $selection, in: ...Date.now, displayedComponents: .date)
                    .accessibilityIdentifier("foodDay.date")
                if loading {
                    ProgressView().accessibilityIdentifier("foodDay.loading")
                } else {
                    summary(response?.result)
                }
            }
            .environment(\.calendar, calendar)
            .navigationTitle("Пищевой день")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Готово") { dismiss() }
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Обновить", systemImage: "arrow.clockwise") { refresh += 1 }
                        .disabled(loading || presenter.foodDayNeedsSignIn)
                        .accessibilityIdentifier("foodDay.refresh")
                }
            }
        }
        .task(id: request) {
            let loaded = await presenter.foodDaySummary(date: request.day)
            guard !Task.isCancelled else { return }
            response = Response(request: request, result: loaded)
        }
    }

    @ViewBuilder
    private func summary(_ result: FoodDaySummaryResult?) -> some View {
        switch result {
        case let loaded as FoodDaySummaryResult.Loaded:
            let day = loaded.summary
            if day.mealCount == 0 {
                status("Нет приёмов с указанным временем")
            } else {
                Section {
                    LabeledContent("Приёмы с указанным временем", value: day.mealCount.formatted())
                        .accessibilityIdentifier("foodDay.mealCount")
                    LabeledContent("Белок по учтённым данным", value: formattedProtein(day))
                        .accessibilityIdentifier("foodDay.protein")
                }
            }
        case is FoodDaySummaryResult.TimeZoneRequired:
            status("Для пищевого дня нужно указать часовой пояс аккаунта.")
        case is FoodDaySummaryResult.AuthRequired:
            status("Войдите снова, чтобы открыть пищевой день.")
        case is FoodDaySummaryResult.Offline:
            status("Пищевой итог недоступен без связи с сервером.")
        default:
            status("Не удалось загрузить пищевой итог.")
        }
    }

    private func status(_ message: String) -> some View {
        Text(message).foregroundStyle(.secondary).accessibilityIdentifier("foodDay.status")
    }

    private var serverDay: String {
        let components = calendar.dateComponents([.year, .month, .day], from: selection)
        return String(format: "%04d-%02d-%02d", components.year ?? 0, components.month ?? 0, components.day ?? 0)
    }

    private func formattedProtein(_ summary: FoodDaySummary) -> String {
        func grams(_ amount: Int64) -> String {
            (Double(amount) / 1000).formatted(.number.precision(.fractionLength(0...3)))
        }
        if let total = summary.totalProteinMg {
            if total.min != total.max {
                return "\(grams(total.min))–\(grams(total.max)) г"
            }
            let prefix = summary.estimatedProteinMg == nil ? "" : "≈ "
            return "\(prefix)\(grams(total.min)) г"
        }
        if let known = summary.knownProteinMg {
            return "\(grams(known.int64Value)) г"
        }
        return "Неизвестен"
    }
}
#endif
