import HistoryCore
import SwiftUI

struct HistoryScreen: View {
    let presenter: HistoryPresenter
    @State private var presentsSignIn = false

    var body: some View {
        navigation
        #if DEBUG
            .fullScreenCover(isPresented: Binding(
                get: { presenter.diary.isPresented },
                set: { if !$0 { presenter.diary.close() } }
            )) {
                DiaryDemoScreen(presenter: presenter)
            }
            .fullScreenCover(isPresented: Binding(
                get: { presenter.habitWeek.isPresented },
                set: { if !$0 { presenter.habitWeek.close() } }
            )) {
                HabitWeekDemoScreen(presenter: presenter)
            }
            .fullScreenCover(isPresented: Binding(
                get: { presenter.wellbeing.isPresented },
                set: { if !$0 { presenter.wellbeing.close() } }
            )) {
                WellbeingDemoScreen(presenter: presenter)
            }
            .fullScreenCover(isPresented: Binding(
                get: { presenter.weight.isPresented },
                set: { if !$0 { presenter.weight.close() } }
            )) {
                WeightDemoScreen(presenter: presenter)
            }
            .fullScreenCover(isPresented: Binding(
                get: { presenter.accountWeight.isPresented },
                set: { if !$0 { presenter.accountWeight.close() } }
            )) {
                AccountWeightDemoScreen(presenter: presenter)
            }
            .fullScreenCover(isPresented: Binding(
                get: { presenter.mainSleep.isPresented },
                set: { if !$0 { presenter.mainSleep.close() } }
            )) {
                MainSleepDemoScreen(presenter: presenter)
            }
        #endif
    }

    private var needsSignIn: Bool {
        #if DEBUG
        presenter.needsSignIn || presenter.diary.needsSignIn || presenter.habitWeek.needsSignIn
            || presenter.wellbeing.needsSignIn || presenter.accountWeight.needsSignIn || presenter.mainSleep.needsSignIn
        #else
        presenter.needsSignIn
        #endif
    }

    private var navigation: some View {
        NavigationStack {
            Group {
                if !presenter.hasLoaded {
                    ProgressView()
                } else if presenter.isSignedIn {
                    history
                } else {
                    SignInForm(presenter: presenter)
                }
            }
            .navigationTitle("Питание")
            .navigationDestination(for: String.self) { id in
                if let meal = presenter.meals.first(where: { $0.id == id }) {
                    MealDetail(meal: meal)
                } else {
                    ContentUnavailableView("Запись удалена", systemImage: "fork.knife")
                }
            }
            .toolbar {
                if presenter.isSignedIn {
                    #if DEBUG
                    if !needsSignIn {
                        ToolbarItem(placement: .topBarLeading) {
                            Button("Дневник") { presenter.diary.open() }
                                .accessibilityIdentifier("diary.open")
                                .disabled(presenter.isBusy)
                        }
                    }
                    #endif
                    ToolbarItem(placement: .topBarTrailing) {
                        Menu {
                            if needsSignIn {
                                Button("Войти снова") { presentsSignIn = true }
                            }
                            #if DEBUG
                            if !needsSignIn {
                                Button("Привычки", systemImage: "list.bullet") { presenter.habitWeek.open() }
                                    .accessibilityIdentifier("habit.open")
                                Button("Самочувствие", systemImage: "heart") { presenter.wellbeing.open() }
                                    .accessibilityIdentifier("wellbeing.open")
                                Button("Вес аккаунта", systemImage: "scalemass") { presenter.accountWeight.open() }
                                    .accessibilityIdentifier("accountWeight.open")
                                Button("Вес с iPhone", systemImage: "iphone") { presenter.weight.open() }
                                    .accessibilityIdentifier("weight.open")
                                Button("Основная ночь", systemImage: "moon") { presenter.mainSleep.open() }
                                    .accessibilityIdentifier("mainSleep.open")
                            }
                            #endif
                            Button("Обновить", systemImage: "arrow.clockwise") {
                                Task { await presenter.refresh() }
                            }
                            Button("Выйти", systemImage: "rectangle.portrait.and.arrow.right", role: .destructive) {
                                Task { await presenter.signOut() }
                            }
                        } label: {
                            Label("Действия", systemImage: "ellipsis.circle")
                        }
                        #if DEBUG
                        .accessibilityIdentifier("history.actions")
                        #endif
                        .disabled(presenter.isBusy)
                    }
                }
            }
        }
        .sheet(isPresented: $presentsSignIn) {
            NavigationStack {
                SignInForm(presenter: presenter) { presentsSignIn = false }
                    .navigationTitle("Вход")
                    .navigationBarTitleDisplayMode(.inline)
                    .toolbar {
                        ToolbarItem(placement: .cancellationAction) {
                            Button("Отмена") { presentsSignIn = false }
                        }
                    }
            }
        }
    }

    private var history: some View {
        List {
            if let message = presenter.message {
                Text(message)
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
                    .accessibilityIdentifier("history.status")
            }
            if presenter.meals.isEmpty {
                ContentUnavailableView("История пуста", systemImage: "fork.knife")
                    .listRowBackground(Color.clear)
                    .listRowSeparator(.hidden)
            }
            ForEach(presenter.meals, id: \.id) { meal in
                NavigationLink(value: meal.id) {
                    HStack(alignment: .firstTextBaseline) {
                        VStack(alignment: .leading, spacing: 4) {
                            Text(meal.name)
                            Text(MealDetail.formattedDay(meal.date))
                                .font(.subheadline)
                                .foregroundStyle(.secondary)
                        }
                        Spacer()
                        if let mass = MealDetail.formattedMass(meal) {
                            Text(mass)
                                .foregroundStyle(.secondary)
                        }
                    }
                }
                .accessibilityIdentifier("meal.\(meal.id)")
            }
        }
        .listStyle(.insetGrouped)
        .refreshable { await presenter.refresh() }
        .accessibilityIdentifier("history.list")
    }
}

private struct SignInForm: View {
    let presenter: HistoryPresenter
    var onSuccess: () -> Void = {}
    @State private var endpoint = PlatformStorage.defaultEndpoint
    @State private var credential = ""

    var body: some View {
        Form {
            Section("Вход") {
                TextField("Адрес сервера", text: $endpoint, prompt: Text("https://"))
                    .textContentType(.URL)
                    .keyboardType(.URL)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                    .accessibilityIdentifier("login.endpoint")
                SecureField("Ключ входа", text: $credential)
                    .keyboardType(.asciiCapable)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                    .accessibilityIdentifier("login.credential")
                Button("Войти") {
                    let address = endpoint.trimmingCharacters(in: .whitespacesAndNewlines)
                    let key = credential.trimmingCharacters(in: .whitespacesAndNewlines)
                    Task {
                        if await presenter.signIn(endpoint: address, credential: key) {
                            credential = ""
                            onSuccess()
                        }
                    }
                }
                .disabled(presenter.isBusy || endpoint.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                          || credential.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                .accessibilityIdentifier("login.submit")
            }
            if let message = presenter.message {
                Text(message).foregroundStyle(.secondary)
            }
        }
    }
}

private struct MealDetail: View {
    let meal: MealEntry

    var body: some View {
        let mass = Self.formattedMass(meal) ?? "Неизвестна"
        List {
            LabeledContent("Дата", value: Self.formattedDay(meal.date))
            LabeledContent("Масса", value: mass)
                .accessibilityElement(children: .ignore)
                .accessibilityLabel("Масса")
                .accessibilityValue(mass)
                .accessibilityIdentifier("meal.detail.\(meal.id).revision.\(meal.revision)")
            LabeledContent("Ревизия", value: meal.revision.formatted())
            if let protein = meal.proteinMg {
                let grams = Double(protein.intValue) / 1000
                LabeledContent("Белок", value: "\(grams.formatted(.number.precision(.fractionLength(0...3)))) г")
            }
        }
        .navigationTitle(meal.name)
        .navigationBarTitleDisplayMode(.inline)
    }

    static func formattedMass(_ meal: MealEntry) -> String? {
        meal.grams.map { "\($0.intValue.formatted()) г" }
    }

    static func formattedDay(_ raw: String) -> String {
        let components = raw.split(separator: "-").compactMap { Int($0) }
        guard components.count == 3,
              let date = Calendar(identifier: .gregorian).date(from: DateComponents(
                year: components[0], month: components[1], day: components[2]
              )) else { return raw }
        return date.formatted(.dateTime.day().month(.wide).year())
    }
}
